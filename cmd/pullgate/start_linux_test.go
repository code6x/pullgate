package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/bootstrap"
)

const startEnv = "PULLGATE_TEST_START"

// TestStartHelper is no test: it is the program that TestReplacedAtTheStart
// starts. It looks at its own file only when the test says so.
func TestStartHelper(t *testing.T) {
	bin := os.Getenv(startEnv)
	if bin == "" {
		t.Skip("only a helper of TestReplacedAtTheStart")
	}
	fmt.Println("started")
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	s := &bootstrap.Setup{Binary: bin, Self: self()}
	noteStart(s)
	fmt.Printf("was installed: %v, check: %v\n", s.WasInstalled, s.CheckNoUpdate())
}

// TestReplacedAtTheStart: another file takes the place of the installed
// program after its process started, and before it looks at its file for the
// first time. It still knows that it was the installed one
// (code6x/pullgate#290). A program that never was it is not stopped.
func TestReplacedAtTheStart(t *testing.T) {
	me, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	const (
		replaced = "was installed: true, check: an update replaced"
		good     = "was installed: true, check: <nil>"
		other    = "was installed: false, check: <nil>"
	)
	for name, c := range map[string]struct {
		link    bool   // the installed program is a link to the file
		other   bool   // another copy is started, not the installed one
		arg0    string // "" is the path, as systemd gives it
		replace bool
		want    string
	}{
		"replaced, started by systemd":             {replace: true, want: replaced},
		"replaced, started by its name in PATH":    {replace: true, arg0: "pullgate", want: replaced},
		"a link that is replaced":                  {replace: true, link: true, want: replaced},
		"not replaced":                             {want: good},
		"not replaced, a link":                     {link: true, want: good},
		"not replaced, by its name in PATH":        {arg0: "pullgate", want: good},
		"another program, the installed one goes":  {other: true, replace: true, want: other},
		"another program, the installed one stays": {other: true, want: other},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "pullgate")
			start := bin
			write := func(p string) {
				if err := os.WriteFile(p, me, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if c.link {
				write(filepath.Join(dir, "1.0.0"))
				if err := os.Symlink("1.0.0", bin); err != nil {
					t.Fatal(err)
				}
			} else {
				write(bin)
			}
			if c.other {
				start = filepath.Join(dir, "other")
				write(start)
			}
			if err := os.WriteFile(bin+".prev", []byte("the old one"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd, in, out := startHelper(t, start, c.arg0, bin)
			r := bufio.NewReader(out)
			for line := ""; !strings.Contains(line, "started"); {
				if line, err = r.ReadString('\n'); err != nil {
					t.Fatal(err)
				}
			}
			if c.replace {
				if err := os.Rename(bin+".prev", bin); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := io.WriteString(in, "go\n"); err != nil {
				t.Fatal(err)
			}
			said, err := io.ReadAll(r)
			if werr := cmd.Wait(); err != nil || werr != nil {
				t.Fatalf("the helper: %v, %v\n%s", err, werr, said)
			}
			if !strings.Contains(string(said), c.want) {
				t.Fatalf("want %q, got:\n%s", c.want, said)
			}
		})
	}
}

// startHelper starts the program at path as TestStartHelper. Another test that
// starts a program at the same moment may hold the file open for writing for a
// short time (ETXTBSY): then it tries again.
func startHelper(t *testing.T, path, arg0, bin string) (*exec.Cmd, io.Writer, io.Reader) {
	t.Helper()
	for end := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		cmd := exec.Command(path, "-test.run=^TestStartHelper$", "-test.v")
		if arg0 != "" {
			cmd.Args[0] = arg0
		}
		cmd.Env = append(os.Environ(), startEnv+"="+bin)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		err = cmd.Start()
		if err == nil {
			return cmd, in, out
		}
		if !errors.Is(err, syscall.ETXTBSY) || time.Now().After(end) {
			t.Fatal(err)
		}
	}
}
