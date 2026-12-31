package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const keptURL = "git@github.com:example/config-repo.git"

// writeKept writes a config of the owner by hand, for an ssh repo, and the
// files next to it. change edits the text of the config.
func writeKept(t *testing.T, etc, name, head string, change func(string) string, files ...string) {
	t.Helper()
	dir := ""
	if name == "manager" {
		dir = "dir = \"manager\"\n"
	}
	conf := head + "\n[repo]\nurl = \"" + keptURL + "\"\nbranch = \"main\"\n" + dir +
		"deploy_key = \"" + etc + "/" + name + ".key\"\nknown_hosts = \"" + etc + "/" + name + ".known_hosts\"\n" +
		"[commands]\napply = [\"/usr/local/lib/example-apply\"]\ncheck_user = \"pullgate-check-" + name + "\"\n"
	if name == "manager" {
		conf += "[instances]\ngh = \"/usr/bin/gh\"\n[[instances.allow]]\nrepo = \"example-org/example-recipe\"\n"
	}
	if change != nil {
		was := conf
		if conf = change(conf); conf == was {
			t.Fatal("the test changes nothing in the config")
		}
	}
	all := map[string]string{name + ".toml": conf}
	for _, n := range files {
		all[n] = "made by the test\n"
	}
	for n, text := range all {
		if err := os.WriteFile(filepath.Join(etc, n), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// refusedFirst runs bootstrap, which must stop with want in its error, before
// it asks for anything and before it writes anything.
func refusedFirst(t *testing.T, o *Options, out *syncBuf, want ...string) {
	t.Helper()
	list := func() string {
		var all []string
		es, err := os.ReadDir(o.EtcDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			b, err := os.ReadFile(filepath.Join(o.EtcDir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			all = append(all, e.Name()+": "+string(b))
		}
		return strings.Join(all, "\n")
	}
	before := list()
	err := Run(context.Background(), o)
	if err == nil {
		t.Fatalf("it went on:\n%s", out.String())
	}
	if strings.Contains(err.Error()+out.String(), "pasted-secret") {
		t.Error("it shows a value that was pasted into the config")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("no %q in the error: %v", w, err)
		}
	}
	if s := out.String(); strings.Contains(s, "Pairing") || strings.Contains(s, "waiting until git") {
		t.Errorf("it asked before it checked:\n%s", s)
	}
	if after := list(); after != before {
		t.Errorf("it wrote:\n%s", after)
	}
}

// A config that somebody wrote by hand before the first bootstrap
// (code6x/pullgate#321). Bootstrap makes no key for it, so it must not wait
// for one, and must not pair a bot before it says so.
func TestKeptConfigNeedsItsFiles(t *testing.T) {
	key, kh := "config-repo.key", "config-repo.known_hosts"
	const pasted = "pasted-secret-made-by-the-test"
	line := func(key, text string) func(string) string {
		return func(s string) string { return regexp.MustCompile("(?m)^"+key+" = .*\n").ReplaceAllString(s, text) }
	}
	for _, c := range []struct {
		name, head string
		change     func(string) string
		files      []string // that are there
		deployKey  string   // --deploy-key
		want       []string
	}{
		{"no key", `mode = "ask"`, nil, []string{kh}, "", []string{"deploy_key", key, "no such file", "config-repo.toml away"}},
		{"no known hosts", `mode = "ask"`, nil, []string{key}, "", []string{"known_hosts", kh, "no such file", "config-repo.toml away"}},
		{"neither", `mode = "ask"`, nil, nil, "", []string{"deploy_key", "Nothing was written"}},
		{"another key than the run says", `mode = "ask"`, nil, []string{key, kh, "other.key"}, "other.key", []string{"another deploy key"}},
		{"a config that is not good", `mode = "maybe"`, nil, []string{key, kh}, "", []string{"mode", "Nothing was written"}},
		{"no line for the key", `mode = "ask"`, line("deploy_key", ""), []string{key, kh}, "", []string{"needs deploy_key and known_hosts"}},
		{"no line for the known hosts", `mode = "ask"`, line("known_hosts", ""), []string{key, kh}, "", []string{"needs deploy_key and known_hosts"}},
		{"a secret as the path of the key", `mode = "ask"`, line("deploy_key", "deploy_key = \""+pasted+"\"\n"), []string{key, kh}, "", []string{"deploy_key", "clean absolute path"}},
		{"a secret as the path of the known hosts", `mode = "ask"`, line("known_hosts", "known_hosts = \""+pasted+"\"\n"), []string{key, kh}, "", []string{"known_hosts", "not an absolute path"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFx(t)
			f.o.Instances[0].URL = keptURL
			if c.deployKey != "" {
				f.o.Instances[0].DeployKey = filepath.Join(f.etc, c.deployKey)
			}
			writeKept(t, f.etc, "config-repo", c.head, c.change, c.files...)
			refusedFirst(t, f.o, f.out, c.want...)
		})
	}

	t.Run("a key that others can read", func(t *testing.T) {
		f := newFx(t)
		f.o.Instances[0].URL = keptURL
		writeKept(t, f.etc, "config-repo", `mode = "ask"`, nil, key, kh)
		if err := os.Chmod(filepath.Join(f.etc, key), 0o644); err != nil {
			t.Fatal(err)
		}
		refusedFirst(t, f.o, f.out, "deploy_key", key, "Nothing was written")
	})

	// git uses no key for a local repo, so nothing there can stop a run.
	t.Run("a local repo", func(t *testing.T) {
		f := newFx(t)
		writeKept(t, f.etc, "config-repo", `mode = "ask"`, func(s string) string {
			s = strings.Replace(s, keptURL, f.r.Bare, 1)
			return line("deploy_key", "deploy_key = \""+pasted+"\"\n")(s)
		})
		code, done := f.start()
		f.tg.Say(owner, owner, code, false)
		if err := wait(t, done); err != nil {
			t.Fatalf("%v\n%s", err, f.out.String())
		}
		if strings.Contains(f.out.String(), pasted) {
			t.Error("the output shows what is in deploy_key")
		}
	})

	t.Run("both are there", func(t *testing.T) {
		f := newFx(t)
		f.o.Instances[0].URL = keptURL
		f.o.Probe = func(_ context.Context, _, _, k, h string) error {
			if k != filepath.Join(f.etc, key) || h != filepath.Join(f.etc, kh) {
				t.Errorf("git gets %s and %s", k, h)
			}
			return nil
		}
		writeKept(t, f.etc, "config-repo", `mode = "ask"`, nil, key, kh)
		code, done := f.start()
		f.tg.Say(owner, owner, code, false)
		if err := wait(t, done); err != nil {
			t.Fatalf("%v\n%s", err, f.out.String())
		}
	})
}

// The same with --add, --manager and --recipe.
func TestKeptConfigNeedsItsFilesOnEachWay(t *testing.T) {
	t.Run("--add", func(t *testing.T) {
		f := newFx(t)
		code, done := f.start()
		f.tg.Say(owner, owner, code, false)
		if err := wait(t, done); err != nil {
			t.Fatalf("%v\n%s", err, f.out.String())
		}
		o, err := Parse([]string{"--add", "--instance", "app-b", "--repo", keptURL, "--apply", "/usr/local/lib/example-apply"})
		if err != nil {
			t.Fatal(err)
		}
		out := &syncBuf{}
		o.EtcDir, o.ListenerGroup, o.Out = f.etc, f.o.ListenerGroup, out
		writeKept(t, f.etc, "app-b", `mode = "ask"`, nil)
		refusedFirst(t, o, out, "deploy_key", "app-b.key", "Nothing was written")
	})
	t.Run("--manager", func(t *testing.T) {
		f := managerFx(t)
		f.o.Instances[0].URL = keptURL
		writeKept(t, f.etc, "manager", "mode = \"ask\"\non_failure = \"pause\"", nil, "manager.key")
		refusedFirst(t, f.o, f.out, "known_hosts", "manager.known_hosts", "Nothing was written")
	})
	t.Run("--recipe", func(t *testing.T) {
		f := newRecipeFx(t, recipeFiles())
		f.o.Instances[0].URL = keptURL
		writeKept(t, f.etc, f.o.Instances[0].Name, `mode = "ask"`, nil)
		refusedFirst(t, f.o, f.out, "deploy_key", "Nothing was written")
	})
}
