//go:build unix

package verifygh

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/testgit"
)

// fakeGH writes a fake gh into a private folder. It prints version, and
// for attestation verify it writes its arguments to dir/args and prints
// the bundle: the fake bundle is the JSON output of gh. A bundle that
// starts with BROKEN is a bad signature: gh prints the rest, and exits 1.
func fakeGH(t *testing.T, version string) (gh, dir string) {
	t.Helper()
	dir = testgit.PrivateDir(t)
	gh = filepath.Join(dir, "gh")
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo "gh version ` + version + ` (2026-01-01)"; exit 0; fi
printf '%s\n' "$@" > ` + dir + `/args
env > ` + dir + `/env
b=
while [ $# -gt 0 ]; do
  if [ "$1" = --bundle ]; then b=$2; fi
  shift
done
[ -f "$b" ] || { echo "no bundle" >&2; exit 1; }
case "$(head -c 6 "$b")" in BROKEN) tail -n +2 "$b"; echo "signature does not verify" >&2; exit 1;; esac
cat "$b"
`
	if err := os.WriteFile(gh, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return gh, dir
}

func TestRefusesABannerBeforeTheVersion(t *testing.T) {
	gh, _ := fakeGH(t, MinGH)
	if err := os.WriteFile(gh, []byte("#!/bin/sh\necho 'banner'; echo 'gh version 2.100.0 (2026-01-01)'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := call(t, settingsOf(gh)); err == nil || !strings.Contains(err.Error(), "not gh") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

func TestRefusesAGHOthersCanChange(t *testing.T) {
	gh, _ := fakeGH(t, MinGH)
	if err := os.Chmod(gh, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := call(t, settingsOf(gh)); err == nil {
		t.Fatal("a gh that others can write was used")
	}
}

func TestRunRefusesTooMuchOutput(t *testing.T) {
	dir := testgit.PrivateDir(t)
	big := filepath.Join(dir, "big")
	// Good JSON of more than 4 MiB.
	script := "#!/bin/sh\nprintf '['; i=0; while [ $i -lt 70000 ]; do printf '{\"x\":\"%060d\"},' 0; i=$((i+1)); done; printf '{}]'\n"
	if err := os.WriteFile(big, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := run(context.Background(), true, nil, big); err == nil || !strings.Contains(err.Error(), "over") {
		t.Fatalf("err = %v, want a refusal of too much output", err)
	}
}

// A gh that leaves a child with its stdout open does not hold the call
// past the time limit: the process group is killed.
func TestRunKillsTheProcessGroup(t *testing.T) {
	dir := testgit.PrivateDir(t)
	hang := filepath.Join(dir, "hang")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := run(ctx, true, nil, hang); err == nil {
		t.Fatal("a gh that hangs gave no error")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("run waited %s", d)
	}
}

// Without OwnGroup (through the catalog) gh stays in the process group
// of the plugin, so the catalog's kill of that group ends gh too.
func TestRunGroup(t *testing.T) {
	dir := testgit.PrivateDir(t)
	pg := filepath.Join(dir, "pg")
	if err := os.WriteFile(pg, []byte("#!/bin/sh\ncut -d' ' -f5 /proc/$$/stat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	mine := strconv.Itoa(syscall.Getpgrp())
	out, err := run(context.Background(), false, nil, pg)
	if err != nil || strings.TrimSpace(string(out)) != mine {
		t.Fatalf("without own group: pgid %q, want %s (%v)", out, mine, err)
	}
	out, err = run(context.Background(), true, nil, pg)
	if err != nil || strings.TrimSpace(string(out)) == mine {
		t.Fatalf("with own group: pgid %q, the same as this process (%v)", out, err)
	}
}
