package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/source/sourcetest"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/testgit"
)

var (
	testUID    = uint32(os.Getuid())
	testOwners = spool.Owners{ListenerUID: os.Getuid(), ListenerGID: os.Getgid()}
)

func protectedTemp(t *testing.T) string { return testgit.PrivateDir(t) }

// openFolder lets every user change the folder p, with an ACL that the
// mode does not show.
func openFolder(t *testing.T, p string) {
	t.Helper()
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow add_file", p).CombinedOutput(); err != nil {
		t.Fatalf("chmod: %v: %s", err, out)
	}
}

// shortProcess starts a process that ends after about a second.
func shortProcess(t *testing.T) (pid uint32, started int64) {
	cmd := exec.Command("/bin/sleep", "1")
	if err := cmd.Start(); err != nil {
		t.Error(err)
		return 0, 0
	}
	pid = uint32(cmd.Process.Pid)
	started, err := processStart(pid)
	if err != nil {
		t.Error(err)
	}
	go func() { _ = cmd.Wait() }()
	return pid, started
}

// TestProcess: a process with the same ID but another start is not the
// agent, and neither is one that ended, also while nobody asked for its
// result.
func TestProcess(t *testing.T) {
	pid, started, err := thisProcess()
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := openProcess(pid, started); !ok || !p.staysUp(300*time.Millisecond) {
		t.Fatal("this process does not count as one that runs")
	}
	if _, ok := openProcess(pid, started+1); ok {
		t.Fatal("another start counts")
	}
	cmd := exec.Command("/bin/sleep", "0.5")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid = uint32(cmd.Process.Pid)
	if started, err = processStart(pid); err != nil {
		t.Fatal(err)
	}
	p, ok := openProcess(pid, started)
	if !ok || p.staysUp(3*time.Second) {
		t.Fatalf("a process that ended still counts (found: %v)", ok)
	}
	_ = cmd.Wait()
	if _, ok := openProcess(pid, started); ok {
		t.Fatal("a process that is gone still counts")
	}
}

// byHandRig is an agent on the macOS v, with no gh, and a fake release
// server that has version.
func byHandRig(t *testing.T, v, version string) (*swapRig, *sourcetest.Server) {
	t.Helper()
	old := osVersion
	osVersion = func() string { return v }
	t.Cleanup(func() { osVersion = old })
	r := newSwapRig(t, "")
	st, err := r.u.load()
	if err != nil {
		t.Fatal(err)
	}
	st.InProgress = nil
	if err := r.u.save(st); err != nil {
		t.Fatal(err)
	}
	web := sourcetest.NewServer(t, sourcetest.GitHub, Repo)
	web.Publish(version, map[string][]byte{r.u.tarball(version): []byte("x")})
	r.u.Base = web.URL()
	r.u.Cfg.Channels = []config.Channel{{Name: "telegram"}}
	r.u.Cfg.Approvers = []config.Approver{{Name: "owner", Channel: "telegram", ID: "4242", Update: true}}
	return r, web
}

// TestNoGH: a Mac that cannot check a release gets the notice of it once,
// with the way that works there, and /update says the same. It never
// downloads or offers the release.
func TestNoGH(t *testing.T) {
	for _, tc := range []struct{ os, want, not string }{
		{"10.15.7", "--sha256 THE_SHA256", ""},
		{"11.7", "GitHub CLI does not run on macOS 10.15 and 11", ""},
		{"15.1", "sudo sh install-macos.sh --version 0.3.0</code>", "--sha256"},
		{"", "sudo sh install-macos.sh --version 0.3.0</code>", "--sha256"},
	} {
		t.Run("macOS "+tc.os, func(t *testing.T) {
			r, web := byHandRig(t, tc.os, "0.3.0")
			run := func(want Result, messages int) {
				t.Helper()
				if res, err := r.u.Run(context.Background()); err != nil || res != want {
					t.Fatalf("Run: %q, %v; want %q", res, err, want)
				}
				files, err := r.u.Spool.ReadOutbox()
				if err != nil || len(files) != messages {
					t.Fatalf("%d messages, %v; want %d", len(files), err, messages)
				}
				for _, f := range files {
					// No button: /update does not install here.
					if m := f.Message; m.Kind != spool.KindNotice || !m.Expires.IsZero() || !strings.Contains(m.Text, tc.want) || !strings.Contains(m.Text, "<code>0.3.0</code> is out") ||
						(tc.not != "" && strings.Contains(m.Text, tc.not)) {
						t.Fatalf("the notice: %s", m.Text)
					}
				}
			}
			run(ResNoticed, 1)
			run(ResChecked, 1) // the same release by itself: no second notice
			if err := r.u.Spool.WriteCheck("4242"); err != nil {
				t.Fatal(err)
			}
			run(ResNoticed, 2)
			for _, h := range web.Hits() {
				if strings.Contains(h, "/download/") && strings.Contains(h, ".tar.gz") {
					t.Fatalf("the release was downloaded: %s", h)
				}
			}
			if st, err := r.u.load(); err != nil || st.Question != nil {
				t.Fatalf("a question about a release that nobody checked: %+v, %v", st, err)
			}
		})
	}
	t.Run("no newer release", func(t *testing.T) {
		r, _ := byHandRig(t, "10.15.7", "0.2.0")
		if err := r.u.Spool.WriteCheck("4242"); err != nil {
			t.Fatal(err)
		}
		if res, err := r.u.Run(context.Background()); err != nil || res != ResChecked {
			t.Fatalf("Run: %q, %v", res, err)
		}
		files, err := r.u.Spool.ReadOutbox()
		if err != nil || len(files) != 1 || !strings.Contains(files[0].Message.Text, "It is the newest release") {
			t.Fatalf("%+v, %v", files, err)
		}
	})
}

// TestGH: the gh is the one of the config, else the kept one; one that
// others can change is refused.
func TestGH(t *testing.T) {
	r := newSwapRig(t, "")
	kept := filepath.Join(r.u.Root, "bin", "gh")
	if got := r.u.gh(); got != kept {
		t.Fatalf("gh is %s", got)
	}
	if err := r.u.CheckGH(context.Background()); !errors.Is(err, errByHand) {
		t.Fatalf("no gh: %v", err)
	}
	if err := mkdirPrivate(filepath.Dir(kept)); err != nil {
		t.Fatal(err)
	}
	put := func(version string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(kept, fmt.Appendf(nil, "#!/bin/sh\necho 'gh version %s (2026-01-01)'\n", version), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(kept, mode); err != nil {
			t.Fatal(err)
		}
	}
	put("2.102.0", 0o755)
	if err := r.u.CheckGH(context.Background()); err != nil {
		t.Fatalf("a good gh: %v", err)
	}
	put("2.92.0", 0o755)
	if err := r.u.CheckGH(context.Background()); !errors.Is(err, errByHand) {
		t.Fatalf("an old gh: %v", err)
	}
	put("2.102.0", 0o777)
	if err := r.u.CheckGH(context.Background()); !errors.Is(err, errByHand) {
		t.Fatalf("a gh that others can change: %v", err)
	}
	r.u.Cfg.Updates.GH = "/opt/other/gh"
	if got := r.u.gh(); got != "/opt/other/gh" {
		t.Fatalf("gh is %s", got)
	}
}

// TestNewReadsConfigs: every answer of the new pullgate but "ok" stops the
// update before the stop of the agent, and the owner reads why.
func TestNewReadsConfigs(t *testing.T) {
	r := newSwapRig(t, "")
	r.u.Cfg.Path = filepath.Join(r.u.Root, "listener.toml")
	r.u.ReadListener = func(string) (*config.Listener, error) { return nil, nil }
	calls := filepath.Join(r.u.Root, "calls")
	long := "a.toml: [watch] paths: " + strings.Repeat("x", 500) + " Fix: use gate/**"
	for script, want := range map[string]string{
		"echo ok": "",
		"echo 'refused: a.toml: [watch] paths. Fix: use gate/**'": "pullgate 0.3.0 refuses a config of this host: a.toml: [watch] paths. Fix: use gate/**",
		"echo 'refused: " + long + "'":                            long,
		"echo ok; exit 1":                                         "could not check the configs",
		":":                                                       "no clear answer",
		"echo ok; echo more":                                      "no clear answer",
	} {
		r.put(r.u.newExe(), "#!/bin/sh\necho \"$*\" >'"+calls+"'\n"+script+"\n")
		err := r.u.checkConfigs(context.Background(), r.u.newExe(), "0.3.0")
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(stageReason(err), want)) {
			t.Errorf("%s: %v; want %q", script, err, want)
		}
		if b, _ := os.ReadFile(calls); string(b) != "check-configs --config-dir "+r.u.Root+" --files listener.toml\n" {
			t.Errorf("the new pullgate got %q", b)
		}
	}
	// No config that this pullgate reads: fail closed.
	r.u.ReadListener = func(string) (*config.Listener, error) { return nil, os.ErrNotExist }
	if err := r.u.checkConfigs(context.Background(), r.u.newExe(), "0.3.0"); err == nil || !strings.Contains(err.Error(), "reads no config") {
		t.Errorf("no config: %v", err)
	}
}
