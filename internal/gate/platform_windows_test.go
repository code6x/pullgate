package gate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/winsecure"
)

// windowsScript writes one script into a protected folder.
func windowsScript(t *testing.T, root, name, text string) string {
	t.Helper()
	script := filepath.Join(root, name)
	f, err := winsecure.CreateExclusive(script)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(f, text)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return script
}

// powerShellLimit is the time of one PowerShell call here. A call takes
// about 2 seconds on a CI runner. The test scripts use no cmdlet
// (Write-Output, Start-Sleep): the first cmdlet makes PowerShell look
// through all modules of the machine, 11 to 30 seconds each time on a CI
// runner, and once more than a minute (issue 129).
const powerShellLimit = 3 * time.Minute

func TestWindowsPowerShell(t *testing.T) {
	root := filepath.Join(t.TempDir(), "protected")
	if err := winsecure.Mkdir(root); err != nil {
		t.Fatal(err)
	}
	script := windowsScript(t, root, "apply script.ps1", "param([string]$Value)\nif ($Value -ne 'one argument' -or $Env:PULLGATE_SHA -ne 'example') { exit 4 }\n[Console]::Out.WriteLine('applied')\n")
	e := &Env{WindowsRoot: root, Cfg: &config.Instance{Name: "example"}, Log: slog.New(slog.NewTextHandler(t.Output(), nil))}
	ctx, cancel := context.WithTimeout(context.Background(), powerShellLimit)
	defer cancel()
	var output bytes.Buffer
	if err := e.runApplyCommand(ctx, []string{script, "one argument"}, cmdEnv{Tree: root, SHA: "example"}, &output); err != nil {
		t.Fatalf("PowerShell apply failed: %v: %s", err, output.String())
	}
	if !bytes.Contains(output.Bytes(), []byte("applied")) {
		t.Fatal("missing apply output")
	}
	if err := os.Link(script, filepath.Join(root, "another.ps1")); err != nil {
		t.Fatal(err)
	}
	if err := e.runApplyCommand(ctx, []string{script, "one argument"}, cmdEnv{Tree: root, SHA: "example"}, io.Discard); err == nil {
		t.Fatal("ran a script with two hard links")
	}
	if ctx.Err() != nil {
		t.Fatal("the time ended before the check of the hard links")
	}
}

// TestWindowsApplyRunsPrograms: apply and health can run a program by its
// name, and have the usual variables. None comes from the agent.
func TestWindowsApplyRunsPrograms(t *testing.T) {
	root := filepath.Join(t.TempDir(), "protected")
	if err := winsecure.Mkdir(root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATHEXT", ".XYZ")
	t.Setenv("ProgramData", `Q:\agent`)
	t.Setenv("PULLGATE_TEST_AGENT", "secret of the agent")
	script := windowsScript(t, root, "apply.ps1", `$ErrorActionPreference = 'Stop'
$out = whoami.exe
if ($LASTEXITCODE -ne 0 -or -not $out) { [Console]::Out.WriteLine('whoami.exe did not run'); exit 5 }
$out = icacls $PSScriptRoot
if ($LASTEXITCODE -ne 0 -or -not $out) { [Console]::Out.WriteLine('icacls did not run'); exit 6 }
foreach ($n in 'ProgramData', 'ProgramFiles', 'SystemRoot', 'windir', 'TEMP', 'TMP', 'ComSpec') {
    $v = [Environment]::GetEnvironmentVariable($n)
    if (-not $v -or -not ([IO.Directory]::Exists($v) -or [IO.File]::Exists($v))) { [Console]::Out.WriteLine("$n is '$v'"); exit 7 }
}
# A normal user cannot read the TEMP folder, and a file stays only for this run.
[IO.File]::WriteAllText("$Env:TEMP\mine.txt", 'x')
$out = icacls $Env:TEMP
if ($LASTEXITCODE -ne 0) { exit 10 }
$same = $Env:TEMP -eq $Env:TMP
$rights = @($out -match ':\(').Count
[Console]::Out.WriteLine("temp=$Env:TEMP same=$same rights=$rights")
if ($Env:SystemDrive -notmatch '^[A-Z]:$') { [Console]::Out.WriteLine("SystemDrive is '$Env:SystemDrive'"); exit 8 }
if ($Env:PULLGATE_TEST_AGENT) { [Console]::Out.WriteLine('a variable of the agent came in'); exit 9 }
[Console]::Out.WriteLine('programs run')
`)
	e := &Env{WindowsRoot: root, Cfg: &config.Instance{Name: "example"}, Log: slog.New(slog.NewTextHandler(t.Output(), nil))}
	ctx, cancel := context.WithTimeout(context.Background(), powerShellLimit)
	defer cancel()
	var output bytes.Buffer
	if err := e.runApplyCommand(ctx, []string{script}, cmdEnv{Tree: root, SHA: "example"}, &output); err != nil || !strings.Contains(output.String(), "programs run") {
		t.Fatalf("apply: %v: %s", err, output.String())
	}
	m := regexp.MustCompile(`temp=(\S+) same=True rights=2`).FindStringSubmatch(output.String())
	if m == nil || !strings.HasPrefix(filepath.Base(m[1]), applyPrefix) {
		t.Fatalf("want an own TEMP folder with two entries, SYSTEM and Administrators: %s", output.String())
	}
	if _, err := os.Stat(m[1]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the TEMP folder %s is still there: %v", m[1], err)
	}
}

// started sends the first output of a command to seen.
type started struct {
	seen chan string
	once sync.Once
}

func (s *started) Write(p []byte) (int, error) {
	s.once.Do(func() { s.seen <- string(p) })
	return len(p), nil
}

// TestWindowsPowerShellHangs: an apply that hangs is stopped when its
// context ends, and that is an error.
func TestWindowsPowerShellHangs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "protected")
	if err := winsecure.Mkdir(root); err != nil {
		t.Fatal(err)
	}
	script := windowsScript(t, root, "hang.ps1", "[Console]::Out.WriteLine('started')\n[Threading.Thread]::Sleep(3600000)\n")
	e := &Env{WindowsRoot: root, Cfg: &config.Instance{Name: "example"}, Log: slog.New(slog.NewTextHandler(t.Output(), nil))}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &started{seen: make(chan string, 1)}
	done := make(chan error, 1)
	go func() {
		done <- e.runApplyCommand(ctx, []string{script}, cmdEnv{Tree: root, SHA: "example"}, out)
	}()
	select {
	case first := <-out.seen:
		if !strings.HasPrefix(first, "started") { // PowerShell's own error
			t.Fatalf("the output of the script: %q", first)
		}
	case err := <-done:
		t.Fatalf("the script ended: %v", err)
	case <-time.After(powerShellLimit):
		t.Fatal("the script did not start")
	}
	select {
	case err := <-done:
		t.Fatalf("the script did not hang: %v", err)
	case <-time.After(time.Second):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a stopped apply: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the apply was not stopped")
	}
}
