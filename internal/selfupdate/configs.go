package selfupdate

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
)

// CheckConfigsCommand is the command of a new pullgate that reads the
// configs of the host before an update installs it (DESIGN.md section 15,
// "The configs of the host").
const CheckConfigsCommand = "check-configs"

const (
	listenerFile = "listener.toml"

	// The answers of CheckConfigsCommand, one line. An installed pullgate
	// asks a newer one, so they must stay as they are.
	configsOK      = "ok"
	configsRefused = "refused: "

	// maxRefused is the most bytes of the reason in an answer.
	maxRefused = 1000
)

// hasCatalog: plugins.toml is the plugin catalog of this system. Windows
// and macOS have none, so there it is the config of an instance with the
// name plugins. A variable only for the tests.
var hasCatalog = runtime.GOOS == "linux"

// ConfigReader reads the configs of a host as the commands of this
// pullgate do.
type ConfigReader struct {
	Dir string
	UID uint32
	// Listener reads listener.toml of Dir where a system has more rules
	// for it; nil is config.LoadListenerForUpdate.
	Listener func(dir string) (*config.Listener, error)
}

func (r ConfigReader) listener() (*config.Listener, error) {
	if r.Listener != nil {
		return r.Listener(r.Dir)
	}
	return config.LoadListenerForUpdate(filepath.Join(r.Dir, listenerFile), r.UID)
}

// read reads one file of Dir. The error names the file, the key and the
// right form.
func (r ConfigReader) read(file string) error {
	switch {
	case file == listenerFile:
		_, err := r.listener()
		return err
	case file == plugin.File && hasCatalog:
		_, err := plugin.Load(filepath.Join(r.Dir, file), r.UID, plugin.Builtins)
		return err
	}
	name, ok := strings.CutSuffix(file, ".toml")
	if !ok {
		return fmt.Errorf("%q is not a config of a host", file)
	}
	c, err := config.Load(r.Dir, name, r.UID)
	if err != nil {
		return err
	}
	// Who may approve is in both files. A listener.toml that cannot be read
	// is an error of its own.
	if l, lerr := r.listener(); lerr == nil {
		_, err = config.ApprovalFor(c, l)
	}
	return err
}

// good lists the configs of Dir that this pullgate reads without an error.
// One that it refuses already cannot get worse by an update, and the
// update may be what repairs it, so it must not stop one.
func (r ConfigReader) good() (files []string, refused []error, err error) {
	names, err := config.InstanceNames(r.Dir)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot list the configs of the host: %w", err)
	}
	all := []string{listenerFile}
	if _, err := os.Lstat(filepath.Join(r.Dir, plugin.File)); !errors.Is(err, fs.ErrNotExist) {
		all = append(all, plugin.File) // InstanceNames leaves it out on every system
	}
	for _, n := range names {
		all = append(all, n+".toml")
	}
	// Where the file system ignores the case, App.toml is the config of the
	// instance app, but InstanceNames takes only names in lower case.
	if l, err := r.listener(); err == nil && l != nil {
		for _, n := range l.Instances {
			if f := n + ".toml"; !slices.Contains(all, f) {
				all = append(all, f)
			}
		}
	}
	for _, f := range all {
		if err := r.read(f); err != nil {
			refused = append(refused, err)
			continue
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, refused, fmt.Errorf("the installed pullgate reads no config in %s. Fix: run pullgate doctor, and fix what it says", r.Dir)
	}
	return files, refused, nil
}

// CheckConfigs is CheckConfigsCommand: --config-dir DIR --files A,B. It
// prints one line: "ok", or "refused: " and why this pullgate would not
// read the first bad file. It changes nothing.
func CheckConfigs(args []string, r ConfigReader, out io.Writer) error {
	f := flag.NewFlagSet(CheckConfigsCommand, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	dir := f.String("config-dir", "", "")
	list := f.String("files", "", "")
	if err := f.Parse(args); err != nil || f.NArg() > 0 || !filepath.IsAbs(*dir) || *list == "" {
		return errors.New("wrong arguments. Fix: give pullgate " + CheckConfigsCommand + " --config-dir DIR --files listener.toml,NAME.toml; an update runs it")
	}
	r.Dir = *dir
	var bad []string
	for file := range strings.SplitSeq(*list, ",") {
		if err := r.read(file); err != nil {
			bad = append(bad, err.Error())
		}
	}
	answer := configsOK
	if len(bad) > 0 {
		more := ""
		if len(bad) > 1 {
			more = fmt.Sprintf(" (and %d more)", len(bad)-1)
		}
		answer = configsRefused + oneLine(bad[0], maxRefused) + more
	}
	_, err := fmt.Fprintln(out, answer)
	return err
}

// oneLine is s on one line, with only printable characters, and at most
// max bytes of it.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, s)), " ")
	if len(s) > max {
		s = strings.ToValidUTF8(s[:max], "") + " …"
	}
	return s
}

// configArgs are the arguments of CheckConfigsCommand for this host: the
// configs that this, the installed, pullgate reads.
func (u *Updater) configArgs() ([]string, error) {
	path, err := filepath.Abs(u.Cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("the folder of %s: %w", listenerFile, err)
	}
	if filepath.Base(path) != listenerFile {
		// pullgate run and apply read listener.toml, so this is no setup
		// that works, and the wrong file would be checked.
		return nil, fmt.Errorf("the config %s cannot be checked. Fix: name it %s", path, listenerFile)
	}
	r := ConfigReader{Dir: filepath.Dir(path), UID: u.UID, Listener: u.ReadListener}
	files, refused, err := r.good()
	for _, e := range refused {
		u.Log.Warn("the installed pullgate does not read this config, so the new one is not asked about it", "err", e)
	}
	if err != nil {
		return nil, err
	}
	return []string{"--config-dir", r.Dir, "--files", strings.Join(files, ",")}, nil
}
