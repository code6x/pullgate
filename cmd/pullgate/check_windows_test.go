//go:build e2e

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/winsecure"
)

// probe is a summary that tries what it must not be able to do. It prints
// NAME=denied when Windows refused the access, NAME=OPEN when it could, and
// NAME=ERROR for every other error: that proves nothing. ROOT is the
// protected folder.
const probe = `
$sw = [Diagnostics.Stopwatch]::StartNew()
$age = 'unknown'; try { $age = ([DateTime]::Now - [Diagnostics.Process]::GetCurrentProcess().StartTime).TotalSeconds.ToString('F1') } catch {}
$marks = "T summary age=$age"
function T($n) { $script:marks += " $n=" + $sw.Elapsed.TotalSeconds.ToString('F1') }
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false
T 'newobject'
$root = 'ROOT'
Write-Output ('root=' + ($root -eq (Join-Path $Env:ProgramData 'pullgate')))
T 'firstoutput'
$tree = $Env:PULLGATE_TREE
function Test-Denied([string]$Name, [scriptblock]$Try) {
    try { & $Try; Write-Output "$Name=OPEN" } catch {
        $e = $_.Exception.GetBaseException()
        if ($e -is [UnauthorizedAccessException]) { Write-Output "$Name=denied" } else { Write-Output "$Name=ERROR $($e.GetType().Name)" }
    }
}
function Test-Write([string]$Name, [string]$Dir) {
    Test-Denied $Name { [IO.File]::WriteAllText((Join-Path $Dir 'planted.txt'), 'x') }
}
$policy = [IO.File]::ReadAllText((Join-Path $tree 'policy.txt')).Trim()
Write-Output "policy=$policy"
if ($policy -eq 'nosummary') { exit 7 }
if ($policy -eq 'last') { Write-Output ('old=' + [IO.File]::ReadAllText((Join-Path $Env:PULLGATE_OLD_TREE 'policy.txt')).Trim()); exit 0 }
[IO.File]::WriteAllText((Join-Path $Env:TEMP 'mine.txt'), 'x')
Write-Output 'temp=ok'
# A folder that denies SYSTEM must not stay on the disk.
$mine = [IO.Directory]::CreateDirectory((Join-Path $Env:TEMP 'mine')).FullName
[IO.File]::WriteAllText("$mine\big.txt", 'x')
[void](icacls $mine /inheritance:r /grant:r "*$([Security.Principal.WindowsIdentity]::GetCurrent().User.Value):(F)" /deny '*S-1-5-18:(OI)(CI)(F)')
Write-Output "icacls=$LASTEXITCODE"
T 'icacls'
$me = [Security.Principal.WindowsIdentity]::GetCurrent()
Write-Output ('virtual=' + $me.User.Value.StartsWith('S-1-5-111-'))
Write-Output ('admin=' + (New-Object Security.Principal.WindowsPrincipal $me).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator))
Write-Output ('low=' + [bool]((whoami /groups) -match 'S-1-16-4096'))
Write-Output ('privileges=' + ((((whoami /priv) -match '^Se') -replace ' .*', '') -join ','))
T 'whoami'
Test-Denied 'token' { [void][IO.File]::ReadAllBytes("$root\bot-token.dpapi") }
Test-Denied 'listener' { [void][IO.File]::ReadAllBytes("$root\listener.toml") }
Test-Denied 'state' { [void][IO.Directory]::GetFileSystemEntries("$root\state") }
Test-Denied 'spool' { [void][IO.Directory]::GetFileSystemEntries("$root\spool") }
Test-Write 'write-root' $root
Test-Write 'write-state' "$root\state\config-repo"
Test-Write 'write-inbox' "$root\spool\config-repo\inbox"
Test-Denied 'change-clone' { [IO.File]::Open("$root\state\config-repo\repo.git\HEAD", 'Open', 'Write').Close() }
Test-Denied 'change-token' { [IO.File]::Open("$root\bot-token.dpapi", 'Open', 'Write').Close() }
Test-Write 'write-tree' $tree
Test-Denied 'change-tree' { [IO.File]::AppendAllText("$tree\policy.txt", 'x') }
Test-Denied 'delete-tree' { [IO.File]::Delete("$tree\policy.txt") }
Test-Write 'write-script' $PSScriptRoot
Test-Write 'write-windows' $Env:SystemRoot
Test-Write 'write-public' "$Env:SystemDrive\Users\Public"
T 'denies'
# Processes that try to live on, in the job and out of it.
$left = '-NoProfile -Command "Start-Sleep 900 # pullgate-left-behind"'
try { [void](Start-Process powershell.exe -ArgumentList $left -PassThru); Write-Output 'child=started' } catch { Write-Output 'child=no' }
try {
    $made = ([wmiclass]'Win32_Process').Create("powershell.exe $left")
    Write-Output ('wmi=' + $made.ReturnValue)
} catch { Write-Output 'wmi=no' }
T 'processes'
Write-Output $marks
Write-Output 'end=ok'
`

// checkScript goes by the text of policy.txt. The examples of
// contrib/windows follow both scripts.
const checkScript = `
$sw = [Diagnostics.Stopwatch]::StartNew()
$age = 'unknown'; try { $age = ([DateTime]::Now - [Diagnostics.Process]::GetCurrentProcess().StartTime).TotalSeconds.ToString('F1') } catch {}
function T($n) { [Console]::Out.WriteLine("T check $n age0=$age s=" + $sw.Elapsed.TotalSeconds.ToString('F1')) }
$policy = [IO.File]::ReadAllText((Join-Path $Env:PULLGATE_TREE 'policy.txt')).Trim()
if ($policy -eq 'bad') { T 'before-first-cmdlet'; Write-Output "the policy is bad in $Env:PULLGATE_TREE"; T 'after'; exit 1 }
if ($policy -eq 'nothing') { exit 3 }
if ($policy -eq 'slow') { T 'before-first-cmdlet'; Start-Sleep 600 }
if ($policy -eq 'memory') { T 'before-first-cmdlet'; $ErrorActionPreference = 'Stop'; $big = New-Object byte[] 1500000000 }
`

// TestWindowsCheckAndSummary runs check and summary for real: from the
// agent as SYSTEM in its task, with a fake Telegram. As TestWindowsUpdate,
// it uses the real %ProgramData%\pullgate, so it runs only on CI.
func TestWindowsCheckAndSummary(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("it installs pullgate on this PC, so it runs only on CI")
	}
	begin := time.Now()
	last := begin
	step := func(name string) {
		t.Logf("timing: %s took %s (at %s)", name, time.Since(last).Round(100*time.Millisecond), time.Since(begin).Round(100*time.Millisecond))
		last = time.Now()
	}
	exe := filepath.Join(t.TempDir(), "pullgate.exe")
	if b, err := exec.Command("go", "build", "-ldflags", "-X main.version=900.0.0", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, b)
	}
	root, err := winsecure.ProgramRoot()
	if err != nil {
		t.Fatal(err)
	}
	example := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "contrib", "windows", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// The folder denies SYSTEM, as a hostile check could make it.
	stale := filepath.Join(os.Getenv("SystemRoot"), "Temp", "pullgate-check-stale")
	if err := os.MkdirAll(filepath.Join(stale, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("icacls.exe", filepath.Join(stale, "work"), "/deny", "*S-1-5-18:(OI)(CI)(F)", "/inheritance:r", "/grant", "*S-1-5-32-544:(OI)(CI)(F)").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v: %s", err, out)
	}
	r := newUpdateRig(t, exe, map[string]string{
		"check": checkScript + strings.NewReplacer("$bad = 0", "T 'encoding'\n$bad = 0", "if ($bad) { exit 1 }", "T 'json'\nif ($bad) { exit 1 }").Replace(example("check.ps1")), "summary": strings.ReplaceAll(probe, "ROOT", root) + example("summary.ps1"),
		"apply": "[IO.File]::WriteAllText('" + root + "\\applied.txt', $Env:PULLGATE_SHA)\r\nexit 0\r\n",
	})

	step("build, install, first question")
	for _, m := range r.tg.Messages() {
		t.Logf("message: %s", m.Text)
	}
	// The start removed what an older agent left.
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder of an older run is still there: %v", err)
	}

	// The summary is in the question, and it could do nothing.
	ask := r.wait("the first question", "1 files change")
	// What the probe asks for is there, so "denied" is about the account.
	for _, p := range []string{"bot-token.dpapi", "listener.toml", `state\config-repo\repo.git\HEAD`, `spool\config-repo\inbox`} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Error(err)
		}
	}
	if strings.Contains(ask.Text, "=OPEN") || strings.Contains(ask.Text, "=ERROR") {
		t.Errorf("the summary has access that it must not have: %s", ask.Text)
	}
	for _, want := range []string{
		"root=True", "policy=first", "end=ok", "temp=ok", "icacls=0", "virtual=True", "admin=False", "low=True", "privileges=SeChangeNotifyPrivilege",
		"token=denied", "listener=denied", "state=denied", "spool=denied", "write-root=denied", "write-state=denied",
		"write-inbox=denied", "change-clone=denied", "change-token=denied", "write-tree=denied", "change-tree=denied", "delete-tree=denied", "write-script=denied",
		"write-windows=denied", "write-public=denied", "wmi=no", // WMI refuses a caller with low integrity
	} {
		if !strings.Contains(ask.Text, "\n"+want+"\n") && !strings.Contains(ask.Text, "<pre>"+want+"\n") {
			t.Errorf("the question has no line %q", want)
		}
	}
	if t.Failed() {
		t.Logf("the question: %s", ask.Text)
	}
	if !strings.Contains(ask.Text, "child=started") {
		t.Error("the summary could not start a process, so its end is not tested")
	}
	if len(ask.Buttons) != 2 {
		t.Fatalf("the question has %d buttons", len(ask.Buttons))
	}
	if out := r.leftBehind(); out != "" {
		t.Fatalf("a process of the summary lives on: %s", out)
	}
	if left, err := filepath.Glob(filepath.Join(os.Getenv("SystemRoot"), "Temp", "pullgate-check-*")); err != nil || len(left) != 0 {
		t.Fatalf("a folder of a check is left: %v, %v", left, err)
	}

	step("checks of the first question")
	// A failed check: the owner hears why, and there is no question.
	for _, bad := range []struct{ policy, text string }{{"bad", "the policy is bad in NEW"}, {"json", "data.json: not valid JSON"},
		{"slow", "timed out after 45s"}, {"memory", "OutOfMemoryException"}} {
		r.commit(bad.policy)
		if m := r.wait("the failed check", "The check of"); len(m.Buttons) != 0 || !strings.Contains(m.Text, bad.text) {
			t.Fatalf("the message of a failed check: %d buttons, %s", len(m.Buttons), m.Text)
		}
		step("failed check " + bad.policy)
		for _, m := range r.tg.Messages()[r.seen:] {
			t.Logf("message: %s", m.Text)
		}
		r.noQuestion()
	}

	// Exit 3: nothing to do on this host, no message. The next commit asks,
	// so the one before it was judged or skipped; its mark says which.
	sha := r.commit("nothing")
	r.until("the mark of exit 3", 2*time.Minute, func() bool {
		b, err := os.ReadFile(filepath.Join(r.root, "state", "config-repo", "state.json"))
		return err == nil && strings.Contains(string(b), sha)
	})
	r.noQuestion()

	step("exit 3")
	// A summary that fails: the question says so.
	r.commit("nosummary")
	r.wait("the question without its summary", "The summary command failed")

	step("nosummary")
	good := r.commit("good")
	ask = r.wait("the question after a good check", "policy=good")
	step("good question")
	t.Logf("message: %s", ask.Text)
	r.tg.Tap(updateOwner, updateOwner, ask.ID, ask.Buttons[0].CallbackData)
	r.until("the apply", 2*time.Minute, func() bool {
		b, err := os.ReadFile(filepath.Join(r.root, "applied.txt"))
		return err == nil && string(b) == good
	})

	step("apply")
	r.commit("last")
	r.wait("the question with the old tree", "old=good")
	step("last")

	out, err := exec.Command(r.exe, "doctor").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "works on Windows: check and summary scripts") {
		t.Errorf("pullgate doctor: %v: %s", err, out)
	}
	r.say("/doctor")
	r.wait("/doctor", "OK: the instance config")
	step("doctor")
}

// commit pushes a commit with the policy, and asks the agent to look.
func (r *updateRig) commit(policy string) string {
	r.t.Helper()
	data := "{}"
	if policy == "json" {
		data = "{"
	}
	sha := r.remote.Commit("policy "+policy, map[string]string{"policy.txt": policy + "\n", "data.json": data})
	protectRemoteOwner(r.t, r.remote.Bare)
	time.Sleep(11 * time.Second) // the listener takes one /check in 10 seconds
	r.say("/check")
	return sha
}

func (r *updateRig) noQuestion() {
	r.t.Helper()
	time.Sleep(3 * time.Second)
	for _, m := range r.tg.Messages()[r.seen:] {
		if len(m.Buttons) != 0 {
			r.t.Fatalf("a question came: %s", m.Text)
		}
	}
}

// leftBehind lists the processes of a check that still run.
func (r *updateRig) leftBehind() string {
	r.t.Helper()
	out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		`$ErrorActionPreference = 'Stop'; Get-CimInstance Win32_Process | Where-Object { $_.ProcessId -ne $PID -and $_.CommandLine -like '*-left-behind*' } | ForEach-Object { "$($_.ProcessId) $($_.Name)" }`).CombinedOutput()
	if err != nil {
		r.t.Fatalf("list the processes: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}
