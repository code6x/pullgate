// Package hostconfig is the config instance (DESIGN.md section 38): it
// changes the config of the host, /etc/pullgate, from a folder of the host
// repo, after a tap. check and summary run as the check user on the trees
// and the view of the host that root wrote; apply and health run as root,
// trust nothing that the check said, and decide again.
package hostconfig

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/hostfolder"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
)

// Host is where the config of this host is.
type Host struct {
	Etc   string // /etc/pullgate
	State string // /var/lib/pullgate
	// RecipeDir is the folder of the recipes; "" is recipe.DefaultDir.
	RecipeDir string
	UID       uint32 // the owner of the files: root (the test user in tests)
	Now       time.Time

	// at is called after a step of a write ("written NAME", "synced DIR");
	// only tests set it.
	at func(what string)
}

func (h Host) did(what string) {
	if h.at != nil {
		h.at(what)
	}
}

// options are the checks of a folder for this host. A user other than root
// is a test: there every user is the test user, and paths are below /tmp.
func (h Host) options() hostfolder.Options {
	return hostfolder.Options{Test: h.UID != 0, SameUserOK: h.UID != 0, EtcDir: h.Etc, RecipeDir: h.RecipeDir}
}

// View is the config of the host now, in the form of a folder of the host
// repo, with the rules that only root sets.
type View struct {
	Instance string            `json:"instance"` // the config instance
	Files    map[string][]byte `json:"files"`
	Rules    config.HostConfig `json:"rules"`
	Pairings []Pairing         `json:"pairings,omitempty"`
	// Options of the checks, so that the check user checks as root does.
	Options hostfolder.Options `json:"options"`
}

// Hash is over what the question compares with: the files and the rules.
// A new pairing changes nothing on the host, so it is not in the hash.
func (v *View) Hash() string {
	c := *v
	c.Pairings = nil
	b, _ := json.Marshal(&c) //nolint:errchkjson // only strings, bytes and bools; a map is sorted
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Token binds an approval to what the question showed: the config of the
// host (view, a Hash), and the lines of the changes.
func Token(view string, lines []string) string {
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return view + "-" + hex.EncodeToString(sum[:])
}

// Encode is the view as JSON.
func (v *View) Encode() []byte {
	b, _ := json.Marshal(v) //nolint:errchkjson // as in Hash
	return append(b, '\n')
}

// ReadView reads the file of PULLGATE_CONFIG_FILE.
func ReadView(path string) (*View, error) {
	if path == "" {
		return nil, errors.New("PULLGATE_CONFIG_FILE is not set: pullgate host-config check and summary run only as commands of the config instance (pullgate run sets it)")
	}
	b, err := os.ReadFile(path) //nolint:gosec // written by root for this run
	if err != nil {
		return nil, err
	}
	v := &View{}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return nil, fmt.Errorf("the view of the host: %w", err)
	}
	return v, nil
}

// HostView reads the config of the host as root. cfg is the config
// instance. It refuses a host whose config the folder cannot hold (a
// secret, an old key): then the check user must not see it either.
func HostView(h Host, cfg *config.Instance) (*View, error) {
	if cfg.Config == nil {
		return nil, fmt.Errorf("%s has no [config] block, so %s is not the config instance", cfg.Path, cfg.Name)
	}
	v := &View{Instance: cfg.Name, Files: map[string][]byte{}, Rules: *cfg.Config, Options: h.options()}
	read := func(name string) error {
		p := filepath.Join(h.Etc, name)
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err := config.CheckConfigFile(p, h.UID); err != nil {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // checked just above
		if err != nil {
			return err
		}
		v.Files[name] = b
		return nil
	}
	for _, n := range []string{hostfolder.ListenerFile, plugin.File} {
		if err := read(n); err != nil {
			return nil, err
		}
	}
	names, err := config.InstanceNames(h.Etc)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		for _, f := range []string{n + ".toml", n + hostfolder.KnownHostsSuffix} {
			if err := read(f); err != nil {
				return nil, err
			}
		}
		r, err := recipe.ReadInstanceRecord(recipe.RecordPath(h.Etc, n))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if v.Files[n+hostfolder.RecipeSuffix], err = recipeText(r); err != nil {
			return nil, err
		}
	}
	if sum := sha256.Sum256(v.Files[cfg.Name+".toml"]); cfg.SHA256 != "" && hex.EncodeToString(sum[:]) != cfg.SHA256 {
		return nil, fmt.Errorf("%s changed while pullgate ran. The next run reads it again", cfg.Path)
	}
	f, errs := hostfolder.Parse(v.Files, v.Options)
	if len(errs) > 0 {
		return nil, fmt.Errorf("the config of this host cannot be kept in a folder: %w. Until then nothing is asked", errors.Join(errs...))
	}
	if err := checkLevels(f, cfg.Name, v.Options.SameUserOK); err != nil {
		return nil, err
	}
	if v.Pairings, err = LoadPairings(h); err != nil {
		return nil, err
	}
	return v, nil
}

// checkLevels: the host has one config instance, with a check user of its
// own, and it has the level
// "signed" when anything of the host has it. Else a tap in the chat could
// take the level away.
func checkLevels(f *hostfolder.Folder, name string, sameUserOK bool) error {
	own, checkUser := "", ""
	users := map[string]string{}
	signed := f.Listener.ApprovalLevel == config.LevelSigned
	for i := range f.Instances {
		in := &f.Instances[i]
		switch {
		case in.Name == name:
			own, checkUser = in.Config.ApprovalLevel, in.Config.Commands.CheckUser
		case in.Config.Config != nil:
			return fmt.Errorf("%s and %s are both config instances ([config]); a host has one. Fix: remove [config] from one of them", name, in.Name)
		}
		if in.Name != name {
			users[in.Config.Commands.CheckUser] = in.Name
		}
		signed = signed || in.Config.ApprovalLevel == config.LevelSigned
	}
	if n, ok := users[checkUser]; ok && !sameUserOK {
		return fmt.Errorf("the config instance %s and %s have the same check_user %s, so code of another repo could change what the question shows. Fix: give %s a check_user of its own", name, n, checkUser, name)
	}
	if signed && own != config.LevelSigned && f.Listener.ApprovalLevel != config.LevelSigned {
		return fmt.Errorf("an instance of this host has approval_level = \"signed\", but the config instance %s has not, so a tap in the chat could change that instance. Fix: set approval_level = \"signed\" in %s.toml", name, name)
	}
	return nil
}

// recipeText is the record of a recipe as NAME.recipe.toml.
func recipeText(r *recipe.InstanceRecord) ([]byte, error) {
	t := map[string]string{"sha256": r.SHA256, "recipe_instance": r.Instance, "signer_workflow": r.SignerWorkflow}
	if r.URL != "" {
		t["recipe"] = r.URL
	} else {
		t["project"], t["version"], t["file"], t["source"], t["base"] = r.Repo, r.Version, r.File, r.Source, r.Base
	}
	for k, v := range t {
		if v == "" {
			delete(t, k)
		}
	}
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(t); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
