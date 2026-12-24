package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/recipe"
)

// replaceFx is a paired host with the instance config-repo, set up by
// hand in mode auto, and the options of pullgate add for its replace.
type replaceFx struct {
	*recipeFx
	old string
}

func newReplaceFx(t *testing.T, files map[string]string) *replaceFx {
	t.Helper()
	f := &replaceFx{recipeFx: newRecipeFx(t, files, "--add", "--replace-config")}
	f.o.TokenStdin, f.o.APIURL, f.o.Stdin = false, DefaultAPI, strings.NewReader("")
	f.paired()
	lp := filepath.Join(f.etc, "listener.toml")
	b, err := os.ReadFile(lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lp, []byte(strings.Replace(string(b), `["other"]`, `["other", "config-repo"]`, 1)), 0o640); err != nil {
		t.Fatal(err)
	}
	f.old = f.keptConfig(f.r.Bare)
	if err := os.Chmod(f.o.instanceConfig("config-repo"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.o.Setup.StateDir, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := owned.Save(f.o.Setup.StateDir, map[string]string{"config-repo.toml": config.ModeAuto}); err != nil {
		t.Fatal(err)
	}
	f.o.ReplaceSHA256 = owned.Hash([]byte(f.old))
	return f
}

func (f *replaceFx) baks() []string {
	f.t.Helper()
	l, err := filepath.Glob(f.o.instanceConfig("config-repo") + ".bak-*")
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (f *replaceFx) mode() string {
	f.t.Helper()
	e, err := owned.Load(f.o.Setup.StateDir, f.o.Setup.UID)
	if err != nil {
		f.t.Fatal(err)
	}
	return e["config-repo.toml"]
}

// same checks that the old instance is as it was: the config with its
// file mode, no record, no copy, and the recorded mode.
func (f *replaceFx) same(text string) {
	f.t.Helper()
	p := f.o.instanceConfig("config-repo")
	b, err := os.ReadFile(p)
	if err != nil || string(b) != text {
		f.t.Fatalf("the old config is not there (%v):\n%s", err, b)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o640 {
		f.t.Fatalf("the file mode changed: %v %v", fi.Mode(), err)
	}
	if _, err := os.Lstat(recipe.RecordPath(f.etc, "config-repo")); err == nil {
		f.t.Fatal("a recipe record is left")
	}
	if l := f.baks(); len(l) != 0 {
		f.t.Fatalf("copies are left: %v", l)
	}
	if m := f.mode(); m != config.ModeAuto {
		f.t.Fatalf("the recorded mode is %q", m)
	}
}

func TestReplaceWritesTheRecipesConfig(t *testing.T) {
	f := newReplaceFx(t, recipeFiles())
	pv, err := Preflight(context.Background(), f.o)
	if err != nil {
		t.Fatalf("preflight: %v\n%s", err, f.out.String())
	}
	f.same(f.old)
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("replace: %v\n%s", err, f.out.String())
	}
	b, _ := os.ReadFile(f.o.instanceConfig("config-repo"))
	if string(b) != string(pv.Config) || !strings.Contains(string(b), `check_user = "pullgate-check-old"`) {
		t.Fatalf("the config is not the one of the preview:\n%s", b)
	}
	l := f.baks()
	if len(l) != 1 || l[0] != f.o.Backup {
		t.Fatalf("copies: %v, Backup %q", l, f.o.Backup)
	}
	if b, _ := os.ReadFile(l[0]); string(b) != f.old {
		t.Fatalf("the copy is not the old config:\n%s", b)
	}
	if _, err := recipe.ReadInstanceRecord(recipe.RecordPath(f.etc, "config-repo")); err != nil {
		t.Fatal(err)
	}
	// The log of pullgate add must not hold the old config.
	if strings.Contains(f.out.String(), "/usr/local/lib/old/apply.sh") {
		t.Fatalf("the output shows the old config:\n%s", f.out.String())
	}
	if f.mode() != config.ModeAsk {
		t.Fatalf("the recorded mode is %q", f.mode())
	}
	if _, err := os.Lstat(filepath.Join(f.etc, "config-repo.key")); err == nil {
		t.Fatal("a new deploy key was made")
	}
	lc, err := config.LoadListenerForUpdate(filepath.Join(f.etc, "listener.toml"), uint32(os.Geteuid()))
	if err != nil || !slices.Equal(lc.Instances, []string{"other", "config-repo"}) {
		t.Fatalf("listener.toml: %+v %v", lc, err)
	}
}

// TestReplaceStopsAtEachStep: whatever step fails, the old instance has
// its old config, no record of the recipe, and the recorded mode.
func TestReplaceStopsAtEachStep(t *testing.T) {
	bad := recipeFiles()
	bad["setup.sh"] = "#!/bin/sh\nexit 3\n"
	for _, c := range []struct {
		name  string
		files map[string]string
		do    func(f *replaceFx, stop context.CancelFunc)
		want  string
	}{
		{"the recipe is another file", recipeFiles(), func(f *replaceFx, _ context.CancelFunc) { f.o.Fetcher.WantSHA256 = strings.Repeat("0", 64) }, "SHA-256"},
		{"systemctl daemon-reload fails", recipeFiles(), func(f *replaceFx, _ context.CancelFunc) { f.failSystemctl("daemon-reload") }, "daemon-reload"},
		{"git cannot read the repo", recipeFiles(), func(f *replaceFx, _ context.CancelFunc) {
			f.o.RemoteWait = 0
			f.o.Probe = func(context.Context, string, string, string, string) error { return os.ErrPermission }
		}, "git cannot read the repo"},
		{"the setup of the recipe fails", bad, func(*replaceFx, context.CancelFunc) {}, "the setup of the recipe failed"},
		{"the state folder cannot be made", recipeFiles(), func(f *replaceFx, _ context.CancelFunc) {
			if err := os.WriteFile(filepath.Join(f.o.Setup.StateDir, "config-repo"), nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, "not a directory"},
		// From here on the new config was written.
		{"doctor finds a problem", recipeFiles(), func(f *replaceFx, _ context.CancelFunc) { f.problem[true] = 1 }, "no unit was enabled"},
		{"systemctl enable fails", recipeFiles(), func(f *replaceFx, _ context.CancelFunc) { f.failSystemctl("enable") }, "systemctl enable"},
		{"doctor finds a problem with the units", recipeFiles(), func(f *replaceFx, _ context.CancelFunc) { f.problem[false] = 1 }, "the units are enabled, but"},
		{"root stops pullgate add", recipeFiles(), func(f *replaceFx, stop context.CancelFunc) {
			f.o.Setup.Doctor = func(context.Context, bool, []string) int {
				b, _ := os.ReadFile(f.o.instanceConfig("config-repo"))
				if string(b) == f.old {
					f.t.Error("the new config was not written yet, so this tests nothing")
				}
				stop()
				return 1
			}
		}, "no unit was enabled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newReplaceFx(t, c.files)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			c.do(f, stop)
			err := Run(ctx, f.o)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "ALSO") {
				t.Fatalf("err = %v, want %q\n%s", err, c.want, f.out.String())
			}
			f.same(f.old)
			if f.o.Backup != "" {
				t.Fatalf("Backup is %q", f.o.Backup)
			}
		})
	}
}

func (f *replaceFx) failSystemctl(verb string) {
	was := f.o.Setup.Systemctl
	f.o.Setup.Systemctl = func(ctx context.Context, args ...string) (string, error) {
		if args[0] == verb {
			return "", os.ErrPermission
		}
		return was(ctx, args...)
	}
}

// TestReplacePutsTheOldRecordBack: the record of an earlier recipe comes
// back with the old config.
func TestReplacePutsTheOldRecordBack(t *testing.T) {
	f := newReplaceFx(t, recipeFiles())
	rec := recipe.InstanceRecord{URL: "https://github.com/example-org/old-recipe/releases/download/v1.0.0/old_1.0.0_recipe.tar.gz",
		Repo: "example-org/old-recipe", Version: "1.0.0", File: "old_1.0.0_recipe.tar.gz", SHA256: strings.Repeat("1", 64), Dir: "/x", Instance: "old"}
	rp := recipe.RecordPath(f.etc, "config-repo")
	if err := os.WriteFile(rp, rec.Encode(), 0o644); err != nil {
		t.Fatal(err)
	}
	f.o.Setup.Doctor = func(context.Context, bool, []string) int {
		if b, _ := os.ReadFile(rp); string(b) == string(rec.Encode()) {
			t.Error("the new record was not written yet, so this tests nothing")
		}
		if b, _ := os.ReadFile(f.o.BackupRecord); string(b) != string(rec.Encode()) {
			t.Errorf("no copy of the old record: %q", f.o.BackupRecord)
		}
		return 1
	}
	if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "no unit was enabled") {
		t.Fatalf("err = %v", err)
	}
	if l, _ := filepath.Glob(rp + ".bak-*"); len(l) != 0 {
		t.Fatalf("copies are left: %v", l)
	}
	if b, _ := os.ReadFile(rp); string(b) != string(rec.Encode()) {
		t.Fatalf("the old record is not back:\n%s", b)
	}
}

// TestReplaceNeedsTheConfigOfTheQuestion: a config that is gone or
// changed, before the start or while the setup runs, is never replaced.
func TestReplaceNeedsTheConfigOfTheQuestion(t *testing.T) {
	t.Run("changed before", func(t *testing.T) {
		f := newReplaceFx(t, recipeFiles())
		text := strings.Replace(f.old, "mode = \"auto\"", "mode = \"off\"", 1)
		if err := os.WriteFile(f.o.instanceConfig("config-repo"), []byte(text), 0o640); err != nil {
			t.Fatal(err)
		}
		for what, run := range map[string]func() error{
			"run":       func() error { return Run(context.Background(), f.o) },
			"preflight": func() error { _, err := Preflight(context.Background(), f.o); return err },
		} {
			if err := run(); err == nil || !strings.Contains(err.Error(), "changed since the question") {
				t.Fatalf("%s: %v", what, err)
			}
		}
		f.same(text)
		if _, err := os.Lstat(filepath.Join(f.o.Fetcher.Dir, "..", "setup.out")); err == nil {
			t.Fatal("the setup ran")
		}
	})
	t.Run("gone", func(t *testing.T) {
		f := newReplaceFx(t, recipeFiles())
		if err := os.Remove(f.o.instanceConfig("config-repo")); err != nil {
			t.Fatal(err)
		}
		if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "cannot be replaced") {
			t.Fatal(err)
		}
	})
	t.Run("changed while it runs", func(t *testing.T) {
		f := newReplaceFx(t, recipeFiles())
		text := f.old + "\n[limits]\nsettle = \"1h\"\n"
		// The probe runs after the first checks and before the setup.
		f.o.Probe = func(context.Context, string, string, string, string) error {
			return os.WriteFile(f.o.instanceConfig("config-repo"), []byte(text), 0o640)
		}
		if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "changed since the question") {
			t.Fatal(err)
		}
		f.same(text)
	})
}

// TestReplaceWritesOnlyTheConfigOfTheQuestion: when the recipe makes
// another config than at the question, its setup does not run and nothing
// is written.
func TestReplaceWritesOnlyTheConfigOfTheQuestion(t *testing.T) {
	f := newReplaceFx(t, recipeFiles())
	pv, err := Preflight(context.Background(), f.o)
	if err != nil {
		t.Fatal(err)
	}
	f.o.ReplaceNewSHA256 = strings.Repeat("0", 64)
	if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "another config now") || strings.Contains(f.out.String(), "running the setup") {
		t.Fatalf("err = %v\n%s", err, f.out.String())
	}
	f.same(f.old)
	f.o.ReplaceNewSHA256 = owned.Hash(pv.Config)
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("with the config of the question: %v", err)
	}
}

// TestReplaceKeepsTheOwnersSettings: the config of the question keeps the
// settings of the owner, with the real render of the recipe.
func TestReplaceKeepsTheOwnersSettings(t *testing.T) {
	f := newReplaceFx(t, recipeFiles())
	text := "approvers = [\"owner\"]\n" + f.old + "\n[limits]\nsettle = \"1h\"\nallow_older = true\n\n[[sink]]\nname = \"hooks\"\nplugin = \"code6x.pullgate/sink-http\"\nsettings = { url = \"https://hooks.example.com/x\" }\n"
	p := f.o.instanceConfig("config-repo")
	if err := os.WriteFile(p, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	old, err := config.Parse(p, "config-repo", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	f.o.ReplaceSHA256 = owned.Hash([]byte(text))
	pv, err := Preflight(context.Background(), f.o)
	if err != nil {
		t.Fatalf("%v\n%s", err, f.out.String())
	}
	c, err := config.Parse(p, "config-repo", pv.Config)
	if err != nil {
		t.Fatal(err)
	}
	if c.Repo != old.Repo || c.Commands.CheckUser != old.Commands.CheckUser || c.OnFailure != old.OnFailure ||
		c.Approvers == nil || !slices.Equal(*c.Approvers, *old.Approvers) || c.Limits.Settle != old.Limits.Settle || c.Limits.AllowOlder ||
		len(c.Sinks) != 1 || c.Sinks[0].Name != "hooks" || c.Mode != config.ModeAsk {
		t.Fatalf("the settings of the owner are not kept:\n%s", pv.Config)
	}
}

// TestReplaceChangeWhileItWaitsForTheLock: a change by hand while the
// write waits for the lock of the updates is seen, and kept.
func TestReplaceChangeWhileItWaitsForTheLock(t *testing.T) {
	f := newReplaceFx(t, recipeFiles())
	text := f.old + "\n[limits]\nsettle = \"1h\"\n"
	var free func()
	f.o.Probe = func(context.Context, string, string, string, string) error {
		free = holdUpdateLock(t, f.o.Setup) // the units are written; the next lock is the one of the write
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), f.o) }()
	for i := 0; !strings.Contains(f.out.String(), "Waiting for"); i++ {
		if i > 1000 {
			t.Fatalf("it did not wait:\n%s", f.out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.WriteFile(f.o.instanceConfig("config-repo"), []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	free()
	if err := wait(t, done); err == nil || !strings.Contains(err.Error(), "changed since the question") || strings.Contains(err.Error(), "ALSO") {
		t.Fatalf("err = %v", err)
	}
	f.same(text)
}

// TestReplaceKeepsAChangeOfSomeoneElse: when NAME.toml is neither the new
// nor the old config, a failure does not write over it, and the copy of
// the old one stays.
func TestReplaceKeepsAChangeOfSomeoneElse(t *testing.T) {
	f := newReplaceFx(t, recipeFiles())
	p := f.o.instanceConfig("config-repo")
	f.o.Setup.Doctor = func(context.Context, bool, []string) int {
		if err := os.WriteFile(p, []byte("# by hand\n"), 0o600); err != nil {
			t.Error(err)
		}
		return 1
	}
	err := Run(context.Background(), f.o)
	if err == nil || !strings.Contains(err.Error(), "ALSO") || !strings.Contains(err.Error(), f.o.Backup) || f.o.Backup == "" {
		t.Fatalf("err = %v, Backup %q", err, f.o.Backup)
	}
	if b, _ := os.ReadFile(p); string(b) != "# by hand\n" {
		t.Fatalf("the change was written over:\n%s", b)
	}
	if b, _ := os.ReadFile(f.o.Backup); string(b) != f.old {
		t.Fatal("the copy of the old config is gone")
	}
}

// TestReplaceOptions: a replace with other options is refused.
func TestReplaceOptions(t *testing.T) {
	for what, do := range map[string]func(o *Options){
		"new":                    func(o *Options) { o.New = true },
		"without replace-config": func(o *Options) { o.ReplaceConfig = false },
		"without --add":          func(o *Options) { o.Add = false },
		"two instances":          func(o *Options) { o.Instances = append(o.Instances, Instance{Name: "second"}) },
	} {
		f := newReplaceFx(t, recipeFiles())
		do(f.o)
		if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "a replace needs") {
			t.Fatalf("%s: %v", what, err)
		}
		f.same(f.old)
	}
}
