package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/state"
)

// holdRecipe takes the recipe lock of config-repo as another program does.
func holdRecipe(t *testing.T, s *Setup, command string) (free func()) {
	t.Helper()
	other := *s
	other.Command = command
	free, err := (&Options{Setup: &other, Out: &syncBuf{}}).lockRecipes(context.Background(), 0, "config-repo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(free)
	return free
}

// TestRecipeLock: the lock is one per instance, a wait has an end and says
// who holds the lock, and a folder that others can write is refused.
func TestRecipeLock(t *testing.T) {
	f := newSetupFx(t)
	if err := os.Mkdir(f.o.Setup.StateDir, 0o711); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	free := holdRecipe(t, f.o.Setup, "pullgate recipe use")
	_, err := f.o.lockRecipes(ctx, 300*time.Millisecond, "config-repo")
	if !errors.Is(err, ErrRecipeBusy) || !strings.Contains(err.Error(), "pullgate recipe use (process ") || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("a busy lock: %v", err)
	}
	if !strings.Contains(f.out.String(), "pullgate recipe use (process ") {
		t.Fatalf("the wait does not say for whom:\n%s", f.out.String())
	}
	// Not all of them: the ones that it got go free again.
	if _, err := f.o.lockRecipes(ctx, 0, "config-repo", "another"); !errors.Is(err, ErrRecipeBusy) {
		t.Fatalf("one of two is busy: %v", err)
	}
	other, err := f.o.lockRecipes(ctx, 0, "another")
	if err != nil {
		t.Fatalf("the lock of another instance: %v", err)
	}
	other()
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.o.lockRecipes(stopped, time.Hour, "config-repo"); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped: %v", err)
	}
	free()
	again, err := f.o.lockRecipes(ctx, 0, "config-repo", "another", "config-repo")
	if err != nil {
		t.Fatalf("a free lock: %v", err)
	}
	again()
	for _, d := range []string{"_recipe/config-repo", "_recipe"} {
		p := filepath.Join(f.o.Setup.StateDir, d)
		if err := os.Chmod(p, 0o777); err != nil {
			t.Fatal(err)
		}
		if _, err := f.o.lockRecipes(ctx, 0, "config-repo"); err == nil || !strings.Contains(err.Error(), "only root can write") {
			t.Fatalf("%s that others can write: %v", d, err)
		}
	}
}

// slowSetup is version v of the recipe, with a setup that writes its version
// to the file "setups", and waits for the file "go" when "slow" is there.
func slowSetup(v string) map[string]string {
	fs := version(v)
	fs["setup.sh"] = `#!/bin/sh
cd "$PULLGATE_RECIPE_DIR/../../../.." || exit 1
echo start ` + v + ` >> setups
while [ -e slow ] && [ ! -e go ]; do sleep 0.05; done
echo end ` + v + ` >> setups
`
	return fs
}

// slowFx is an instance on version 1.2.3 of a recipe with slowSetup, and a
// second bootstrap of the same version, ready to run.
type slowFx struct {
	*updateFx
}

func newSlowFx(t *testing.T) *slowFx {
	t.Helper()
	f := &slowFx{&updateFx{newRecipeFx(t, slowSetup("1.2.3"), "--add", "--replace-config")}}
	f.o.TokenStdin, f.o.APIURL, f.o.Stdin = false, DefaultAPI, strings.NewReader("")
	f.paired()
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, f.out.String())
	}
	// The next bootstrap writes another time into the record.
	f.o.Now = func() time.Time { return time.Now().Add(time.Hour) }
	for _, v := range []string{"1.2.4", "1.2.5"} {
		f.rel.Publish(v, "example_"+v+"_recipe.tar.gz", recipetest.Tarball(t, slowSetup(v)))
	}
	return f
}

func (f *slowFx) file(n string) string { return filepath.Join(filepath.Dir(f.o.Fetcher.Dir), n) }

func (f *slowFx) setups() string {
	b, _ := os.ReadFile(f.file("setups"))
	return strings.Join(strings.Fields(string(b)), " ")
}

func (f *slowFx) touch(n string) {
	f.t.Helper()
	if err := os.WriteFile(f.file(n), nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// waitFor waits until ok is true.
func (f *slowFx) waitFor(what string, ok func() bool) {
	f.t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatalf("%s did not come:\n%s", what, f.out.String())
		}
	}
}

// oneVersion checks that NAME.toml and NAME.recipe are both of version v.
func (f *slowFx) oneVersion(v string) {
	f.t.Helper()
	if got := f.record().Version; got != v || !strings.Contains(f.text(), `"v`+v+`"`) {
		f.t.Fatalf("want version %s; the record has %s, the config:\n%s", v, got, f.text())
	}
}

// TestUpdateWaitsForTheSetupOfABootstrap: an update that comes while a
// bootstrap runs the setup of an older version waits, and installs nothing
// under it. Then it sees that the record is another one, and says so; run
// again, it installs the newer version, and that comes last.
func TestUpdateWaitsForTheSetupOfABootstrap(t *testing.T) {
	f := newSlowFx(t)
	f.touch("slow")
	boot, up := make(chan error, 1), make(chan error, 1)
	go func() { boot <- Run(context.Background(), f.o) }()
	f.waitFor("the setup", func() bool { return strings.HasSuffix(f.setups(), "start 1.2.3") })
	go func() { up <- f.update("1.2.4", false, false) }()
	f.waitFor("the wait", func() bool { return strings.Contains(f.out.String(), "waiting for ") })
	select {
	case err := <-up:
		t.Fatalf("the update did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	f.oneVersion("1.2.3")
	f.touch("go")
	if err := wait(t, boot); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, f.out.String())
	}
	if err := wait(t, up); err == nil || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("the record changed meanwhile: %v", err)
	}
	f.oneVersion("1.2.3")
	if err := f.update("1.2.4", false, false); err != nil {
		t.Fatal(err)
	}
	f.oneVersion("1.2.4")
}

// TestNoOldSetupAfterAnUpdate: an update installs a newer version after a
// bootstrap read the record and before its setup. The setup of the older
// version does not run, and the newer version stays.
func TestNoOldSetupAfterAnUpdate(t *testing.T) {
	f := newSlowFx(t)
	before := f.setups()
	f.whileFetching(func() {
		if err := f.update("1.2.4", false, false); err != nil {
			t.Errorf("update: %v", err)
		}
	})
	if err := Run(context.Background(), f.o); err == nil || !strings.Contains(err.Error(), "Fix: ") {
		t.Fatalf("bootstrap over a newer version: %v", err)
	}
	if got := f.setups(); got != before {
		t.Fatalf("the older setup ran after the update: %s", got)
	}
	f.oneVersion("1.2.4")
}

// TestTwoUpdatesAtTheSameTime: a second update comes between the compare and
// the writes of the first one. The config and the record name one version at
// the end, and no older version is written over a newer one.
func TestTwoUpdatesAtTheSameTime(t *testing.T) {
	f := newSlowFx(t)
	first, second := f.updater("1.2.4", false, false), f.updater("1.2.5", false, false)
	done := make(chan error, 1)
	now, started := first.Now, false
	first.Now = func() time.Time {
		if !started {
			started = true
			go func() { done <- second.Run(context.Background()) }()
			// It waits for the lock, or, with no lock, it ends now.
			f.waitFor("the second update", func() bool { return strings.Contains(f.out.String(), "waiting for ") || len(done) > 0 })
		}
		return now()
	}
	err1 := first.Run(context.Background())
	err2 := wait(t, done)
	if err1 != nil || err2 == nil || !strings.Contains(err2.Error(), "Fix: ") {
		t.Fatalf("the first: %v; the second: %v", err1, err2)
	}
	f.oneVersion("1.2.4")
}

// TestUseGoesOnAfterABootstrap: recipe use, as an apply calls it, comes while
// a bootstrap runs the setup. It waits, and then installs its version.
func TestUseGoesOnAfterABootstrap(t *testing.T) {
	f := newSlowFx(t)
	if _, err := f.o.Fetcher.Fetch(context.Background(), strings.ReplaceAll(f.url, "1.2.3", "1.2.4")); err != nil {
		t.Fatal(err)
	}
	f.touch("slow")
	boot, use := make(chan error, 1), make(chan error, 1)
	go func() { boot <- Run(context.Background(), f.o) }()
	f.waitFor("the setup", func() bool { return strings.HasSuffix(f.setups(), "start 1.2.3") })
	go func() { use <- f.update("1.2.4", true, false) }()
	f.waitFor("the wait", func() bool { return strings.Contains(f.out.String(), "waiting for ") })
	f.touch("go")
	if err := wait(t, boot); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if err := wait(t, use); err != nil {
		t.Fatalf("recipe use: %v", err)
	}
	f.oneVersion("1.2.4")
}

// TestSetupKeepsTheLockOfAKilledBootstrap: the kernel closes the files of a
// killed bootstrap, but a setup that goes on keeps the lock to its end. After
// a normal end, a daemon that the setup started does not keep it.
func TestSetupKeepsTheLockOfAKilledBootstrap(t *testing.T) {
	f := newSlowFx(t)
	ctx := context.Background()
	busy := func() bool {
		free, err := (&Options{Setup: f.o.Setup, Out: &syncBuf{}}).lockRecipes(ctx, 0, "config-repo")
		if err == nil {
			free()
		}
		return errors.Is(err, ErrRecipeBusy)
	}
	// A setup with a process that goes on until the file "go" is there.
	script := "#!/bin/sh\ncd \"$PULLGATE_RECIPE_DIR/../../../..\" || exit 1\n(while [ ! -e go ]; do sleep 0.05; done) >/dev/null 2>&1 &\n"
	if err := os.WriteFile(filepath.Join(f.dir("1.2.3"), "daemon.sh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.touch("go") })
	rr := &recipeRun{dir: f.dir("1.2.3"), picks: map[string]*recipe.Instance{"config-repo": {Setup: []string{"daemon.sh"}}}}
	setup := func() (free func()) {
		t.Helper()
		free, err := f.o.lockRecipes(ctx, 0, "config-repo")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.o.runSetup(ctx, "config-repo", rr); err != nil {
			t.Fatal(err)
		}
		return free
	}
	setup()
	if err := f.o.recipeLock["config-repo"].Close(); err != nil { // as a kill does, with no free
		t.Fatal(err)
	}
	if !busy() {
		t.Fatal("the lock is free while the setup of a killed bootstrap runs")
	}
	f.touch("go")
	f.waitFor("a free lock after the end of the setup", func() bool { return !busy() })

	if err := os.Remove(f.file("go")); err != nil {
		t.Fatal(err)
	}
	setup()()
	if busy() {
		t.Fatal("a daemon of the setup keeps the lock")
	}
}

// TestReplaceHoldsTheRecipeLockToItsEnd: when a replace fails after its
// writes, the old record goes back under the same lock.
func TestReplaceHoldsTheRecipeLockToItsEnd(t *testing.T) {
	f := newReplaceFx(t, recipeFiles())
	busy := 0
	ctl := f.o.Setup.Systemctl
	f.o.Setup.Systemctl = func(ctx context.Context, args ...string) (string, error) {
		if args[0] != "enable" {
			return ctl(ctx, args...)
		}
		if _, err := (&Options{Setup: f.o.Setup, Out: &syncBuf{}}).lockRecipes(ctx, 0, "config-repo"); errors.Is(err, ErrRecipeBusy) {
			busy++
		}
		return "", errors.New("no bus")
	}
	if err := Run(context.Background(), f.o); err == nil || busy == 0 {
		t.Fatalf("got %v, the lock was busy %d times", err, busy)
	}
	f.same(f.old)
	free, err := f.o.lockRecipes(context.Background(), 0, "config-repo")
	if err != nil {
		t.Fatalf("the lock stays after the end: %v", err)
	}
	free()
}

// TestPutBackCutOffDoesNotWait: a cut-off replace is put back only when no
// other program sets up the recipe of the instance.
func TestPutBackCutOffDoesNotWait(t *testing.T) {
	f := newReplaceFx(t, recipeFiles())
	free := holdRecipe(t, f.o.Setup, "")
	if _, err := PutBackCutOff(context.Background(), f.o, "config-repo", f.o.ReplaceSHA256, "x", "y"); !errors.Is(err, ErrRecipeBusy) {
		t.Fatalf("while the lock is held: %v", err)
	}
	free()
	if ok, err := PutBackCutOff(context.Background(), f.o, "config-repo", f.o.ReplaceSHA256, "x", "y"); err != nil || !ok {
		t.Fatalf("with a free lock: %v %v", ok, err)
	}
}

// TestAnApplyMayRunBootstrap: the apply of an instance holds the lock of the
// instance, and runs bootstrap or recipe update of the same one. Neither
// waits for it.
func TestAnApplyMayRunBootstrap(t *testing.T) {
	f := newSlowFx(t)
	d := state.Dir{Path: filepath.Join(f.o.Setup.StateDir, "config-repo")}
	l, err := d.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	f.o.Setup.LockWait = time.Nanosecond
	if err := Run(context.Background(), f.o); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	u := f.updater("1.2.4", false, false)
	u.Setup.LockWait = time.Nanosecond
	if err := u.Run(context.Background()); err != nil {
		t.Fatalf("recipe update: %v", err)
	}
	if _, err := recipe.ReadInstanceRecord(recipe.RecordPath(f.etc, "config-repo")); err != nil {
		t.Fatal(err)
	}
	f.oneVersion("1.2.4")
}
