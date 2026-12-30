package bootstrap

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/code6x/pullgate/internal/testgit"
)

// openPty is a new pseudo-terminal: the side of the person, and the side
// of the program.
func openPty(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := unix.IoctlSetPointerInt(int(m.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(m.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return m, s
}

func echoes(t *testing.T, tty *os.File) bool {
	t.Helper()
	st, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return st.Lflag&unix.ECHO != 0
}

// TestHelperReadToken is no test of its own: runInTerminal starts it as
// a program in a session of its own, whose terminal is the pty.
func TestHelperReadToken(t *testing.T) {
	ask := os.Getenv("PULLGATE_TEST_ASK")
	if ask == "" {
		t.Skip("only for runInTerminal")
	}
	o, err := Parse(nil)
	if err != nil {
		t.Fatal(err)
	}
	tty := os.NewFile(2, "the terminal")
	o.Out, o.Err = tty, tty
	o.AskPassword[0], o.TokenStdin = ask, ask == "--token-stdin"
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt) // as cmd/pullgate
	defer cancel()
	tok, err := o.readToken(ctx)
	switch {
	case err != nil:
		_, _ = fmt.Fprintln(tty, "RESULT error")
	case tok == token:
		_, _ = fmt.Fprintln(tty, "RESULT the right token")
	default:
		_, _ = fmt.Fprintln(tty, "RESULT another token")
	}
}

// runInTerminal reads the token in a new session on a pty, with the
// program ask, or from stdin for "--token-stdin". The pty is the
// controlling terminal of the session when ctty is true. It types line
// when prompt shows, and returns what the terminal showed.
func runInTerminal(t *testing.T, ctty bool, ask, prompt, line string) (string, *os.File) {
	t.Helper()
	m, s := openPty(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperReadToken$")
	cmd.Env = append(os.Environ(), "PULLGATE_TEST_ASK="+ask)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: ctty, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	go func() { _, _ = io.Copy(out, m) }()
	waitFor := func(what string) {
		t.Helper()
		for i := 0; !strings.Contains(out.String(), what); i++ {
			if i == 400 {
				_ = cmd.Process.Kill()
				t.Fatalf("the terminal does not show %q:\n%s", what, out.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitFor(prompt)
	if _, err := io.WriteString(m, line); err != nil {
		t.Fatal(err)
	}
	waitFor("RESULT ")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the helper: %v\n%s", err, out.String())
	}
	return out.String(), s
}

const askPrompt = "Telegram bot token (from BotFather):"

func checkAsked(t *testing.T, out string, tty *os.File) {
	t.Helper()
	if !strings.Contains(out, "RESULT the right token") || !strings.Contains(out, "Waiting for the bot token") {
		t.Fatalf("the token was not read:\n%s", out)
	}
	if strings.Contains(out, "test-token") {
		t.Fatal("the terminal shows the token")
	}
	if !echoes(t, tty) {
		t.Fatal("the terminal has no echo after the prompt")
	}
}

// The real systemd-ask-password asks on the terminal of bootstrap, not
// through a password agent that nobody runs (issue 154).
func TestTokenPromptInATerminal(t *testing.T) {
	ask, err := exec.LookPath("systemd-ask-password")
	if err != nil {
		t.Skip("no systemd-ask-password here; TestTokenPromptGetsTheTerminal has a fake")
	}
	out, tty := runInTerminal(t, true, ask, askPrompt, token+"\n")
	checkAsked(t, out, tty)
	// With no controlling terminal (su -c, setsid) it prints no prompt and
	// leaves the echo as it is.
	out, tty = runInTerminal(t, false, ask, "Waiting for the bot token", token+"\n")
	checkAsked(t, out, tty)
}

// fakeAsk asks only when its stdin is a terminal, as systemd-ask-password
// does. Its answer goes to stdout.
const fakeAsk = `#!/bin/sh
[ -t 0 ] || { echo "stdin is not a terminal" >&2; exit 9; }
stty -echo
printf '%s ' "$2" >&2
read -r answer
stty echo
printf '%s\n' "$answer"
`

func writeAsk(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(testgit.PrivateDir(t), "ask")
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTokenPromptGetsTheTerminal(t *testing.T) {
	out, tty := runInTerminal(t, true, writeAsk(t, fakeAsk), askPrompt, token+"\n")
	checkAsked(t, out, tty)
}

// A prompt that does not touch the echo, and --token-stdin typed by hand:
// the terminal does not show the token.
func TestTokenIsNotShown(t *testing.T) {
	for _, ask := range []string{writeAsk(t, "#!/bin/sh\nread -r answer\nprintf '%s\\n' \"$answer\"\n"), "--token-stdin"} {
		out, tty := runInTerminal(t, false, ask, "Waiting for the bot token", token+"\n")
		checkAsked(t, out, tty)
	}
}

// A prompt that Ctrl-C kills leaves the terminal without echo:
// bootstrap puts it back.
func TestTokenPromptKilledPutsTheEchoBack(t *testing.T) {
	ask := writeAsk(t, "#!/bin/sh\nstty -echo\nprintf 'ASKED' >&2\nexec sleep 60\n")
	for prompt, ask := range map[string]string{"ASKED": ask, "Waiting for the bot token": "--token-stdin"} {
		out, tty := runInTerminal(t, true, ask, prompt, "\x03")
		if !strings.Contains(out, "RESULT error") {
			t.Fatalf("a killed prompt gave a token:\n%s", out)
		}
		if !echoes(t, tty) {
			t.Fatal("the terminal stayed without echo")
		}
	}
}

// With no terminal and no --token-stdin, bootstrap stops at once: it
// writes nothing and does not start the prompt.
func TestNoTerminalNoTokenStdin(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = r.Close(), w.Close() }()
	for name, in := range map[string]io.Reader{"/dev/null": null, "an open pipe": r, "no file": &bytes.Buffer{}, "nothing": nil} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFx(t)
			ran := filepath.Join(f.etc, "ran")
			f.o.TokenStdin, f.o.Stdin = false, in
			f.o.AskPassword = []string{writeAsk(t, "#!/bin/sh\ntouch "+ran+"\nsleep 60\n")}
			done := make(chan error, 1)
			go func() { done <- Run(context.Background(), f.o) }()
			err := wait(t, done)
			if err == nil || !strings.Contains(err.Error(), "stdin is not a terminal") || !strings.Contains(err.Error(), "Nothing was written. Fix: ") || !strings.Contains(err.Error(), "--token-stdin") {
				t.Fatalf("want the error and the fix, got %v", err)
			}
			if _, err := os.Lstat(ran); err == nil {
				t.Fatal("the prompt was started")
			}
			f.nothingWritten()
			if len(f.added) != 0 || len(f.calls) != 0 {
				t.Fatalf("the setup ran: users %v, systemctl %v", f.added, f.calls)
			}
		})
	}
}
