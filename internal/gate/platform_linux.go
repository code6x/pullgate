package gate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/hostconfig"
	"github.com/code6x/pullgate/internal/instances"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
)

// cmdPath is the PATH of every command.
const cmdPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// badChannels are the channels whose plugin does not pass its checks.
func badChannels(dir string, uid uint32, l *config.Listener) map[string]error {
	return plugin.BadChannels(dir, uid, l)
}

// seeLog says where the log is.
const seeLog = "See the journal of the host."

// listenerLog is the log of the listener, for a fix.
const listenerLog = "the journal of pullgate-listen.service"

// runLog says where the log of a run of the instance name is.
func runLog(name string) string {
	return "See the journal of the host: <code>journalctl -u pullgate-run@" + name + ".service</code>"
}

// makeUser is the command that makes the system user name.
func makeUser(name string) string { return "useradd --system " + name }

// endSandbox stops every process of check_user after a check. The unit of
// the run ends what is still there.
func (e *Env) endSandbox() error {
	e.killSandbox()
	return nil
}

// endApply does nothing on Linux: systemd ends the processes that an
// apply left when its unit ends.
func endApply(*exec.Cmd) {}

// writeView writes the view of the host for the check and the summary of
// a manager (DESIGN.md section 23): they cannot read root's configs, so
// root writes what they need: its allow list, the instances this manager
// added, and every instance name. apply and health make it again
// themselves.
func (e *Env) writeView(t *trees, tag string) (string, error) {
	v, err := instances.HostView(instances.Host{Etc: filepath.Dir(e.Cfg.Path), State: filepath.Dir(e.Dir.Path), Spool: e.Spool.Base}, e.Cfg, e.UID)
	if err != nil {
		return "", err
	}
	p := filepath.Join(t.dir, tag+"-instances.json")
	if err := os.WriteFile(p, v.Encode(), 0o444); err != nil { //nolint:gosec // read-only data for the commands
		return "", err
	}
	return p, nil
}

// configHost is this host, for the config instance.
func (e *Env) configHost() hostconfig.Host {
	return hostconfig.Host{Etc: filepath.Dir(e.Cfg.Path), State: filepath.Dir(e.Dir.Path), UID: e.UID, Now: e.now()}
}

// writeConfigView writes the config of the host for the check and the
// summary of the config instance (DESIGN.md section 38), and returns its
// path and its hash. The check group can read it: HostView refuses a
// config with a secret.
func (e *Env) writeConfigView(t *trees, tag string) (string, string, error) {
	v, err := hostconfig.HostView(e.configHost(), e.Cfg)
	if err != nil {
		return "", "", err
	}
	p := filepath.Join(t.dir, tag+"-config.json")
	if err := os.WriteFile(p, v.Encode(), 0o444); err != nil { //nolint:gosec // read-only data for the commands
		return "", "", err
	}
	return p, v.Hash(), nil
}

// configToken binds the question to the view of the host and to the
// warnings of the summary, which are the lines that the owner reads.
func (e *Env) configToken(view, summary string) string {
	warns, _ := message.SplitWarnings(summary)
	return hostconfig.Token(view, warns)
}

// sameConfig: the config of the host is still the one that the question
// showed. The apply command looks again, under the lock.
func (e *Env) sameConfig(token string) error {
	v, err := hostconfig.HostView(e.configHost(), e.Cfg)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(token, v.Hash()+"-") {
		return errors.New("the config of this host changed after the question, so the old values of the question are not true any more")
	}
	return nil
}

func (e *Env) showRecipe(show func(string, string)) {
	if m := e.Cfg.Instances; m != nil {
		var allowed []string
		for _, a := range m.Allow {
			allowed = append(allowed, a.Repo)
		}
		if len(allowed) == 0 {
			allowed = []string{"none yet ([instances] allow)"}
		}
		show("manager", "adds instances from "+e.Cfg.Repo.Dir+"/instances.toml; allowed: "+strings.Join(allowed, ", "))
	}
	if e.Cfg.Path != "" {
		p := recipe.RecordPath(filepath.Dir(e.Cfg.Path), e.Cfg.Name)
		if r, err := recipe.ReadInstanceRecord(p); err == nil {
			show("recipe", fmt.Sprintf("%s v%s (%s, instance %s, in %s)", r.Repo, r.Version, r.File, r.Instance, r.Dir))
			if r.ManagedBy != "" {
				show("added by", "the manager instance "+r.ManagedBy+" (from the host repo)")
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			show("recipe", fmt.Sprintf("the record %s cannot be read: %v", p, err))
		}
	}
}
