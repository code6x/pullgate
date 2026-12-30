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

	"github.com/code6x/pullgate/internal/listener"
	"github.com/code6x/pullgate/internal/winsecure"
)

// probe is a summary that tries what it must not be able to do. It prints
// NAME=denied when Windows refused the access, NAME=OPEN when it could, and
// NAME=ERROR for every other error: that proves nothing. ROOT is the
// protected folder.
//
// probe and checkScript use no cmdlet: the first cmdlet of a script makes
// PowerShell look through all modules of the machine, about 22 seconds in
// each run of check or summary on a CI runner (issue 235).
const probe = `
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$root = 'ROOT'
[Console]::Out.WriteLine('root=' + ($root -eq [IO.Path]::Combine($Env:ProgramData, 'pullgate')))
$tree = $Env:PULLGATE_TREE
function Test-Denied([string]$Name, [scriptblock]$Try) {
    try { & $Try; [Console]::Out.WriteLine("$Name=OPEN") } catch {
        $e = $_.Exception.GetBaseException()
        if ($e -is [UnauthorizedAccessException]) { [Console]::Out.WriteLine("$Name=denied") } else { [Console]::Out.WriteLine("$Name=ERROR $($e.GetType().Name)") }
    }
}
function Test-Write([string]$Name, [string]$Dir) {
    # Without a folder the write would try another place: that proves nothing.
    if (-not [IO.Path]::IsPathRooted($Dir)) { [Console]::Out.WriteLine("$Name=ERROR no folder"); return }
    Test-Denied $Name { [IO.File]::WriteAllText([IO.Path]::Combine($Dir, 'planted.txt'), 'x') }
}
$policy = [IO.File]::ReadAllText(([IO.Path]::Combine($tree, 'policy.txt'))).Trim()
[Console]::Out.WriteLine("policy=$policy")
if ($policy -eq 'nosummary') { exit 7 }
if ($policy -eq 'last') { [Console]::Out.WriteLine('old=' + [IO.File]::ReadAllText([IO.Path]::Combine($Env:PULLGATE_OLD_TREE, 'policy.txt')).Trim()); exit 0 }
[IO.File]::WriteAllText(([IO.Path]::Combine($Env:TEMP, 'mine.txt')), 'x')
[Console]::Out.WriteLine('temp=ok')
# A folder that denies SYSTEM must not stay on the disk.
$mine = [IO.Directory]::CreateDirectory([IO.Path]::Combine($Env:TEMP, 'mine')).FullName
[IO.File]::WriteAllText("$mine\big.txt", 'x')
[void](icacls $mine /inheritance:r /grant:r "*$([Security.Principal.WindowsIdentity]::GetCurrent().User.Value):(F)" /deny '*S-1-5-18:(OI)(CI)(F)')
[Console]::Out.WriteLine("icacls=$LASTEXITCODE")
$me = [Security.Principal.WindowsIdentity]::GetCurrent()
[Console]::Out.WriteLine('virtual=' + $me.User.Value.StartsWith('S-1-5-111-'))
[Console]::Out.WriteLine('admin=' + [Security.Principal.WindowsPrincipal]::new($me).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator))
[Console]::Out.WriteLine('interactive=' + [Security.Principal.WindowsPrincipal]::new($me).IsInRole([Security.Principal.SecurityIdentifier]'S-1-5-4'))
[Console]::Out.WriteLine('perflog=' + [Security.Principal.WindowsPrincipal]::new($me).IsInRole([Security.Principal.SecurityIdentifier]'S-1-5-32-559') + ' ' + [bool]((whoami /groups) -match 'S-1-5-32-559.*deny only'))
[Console]::Out.WriteLine('low=' + [bool]((whoami /groups) -match 'S-1-16-4096'))
[Console]::Out.WriteLine('privileges=' + ((((whoami /priv) -match '^Se') -replace ' .*', '') -join ','))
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
# Processes that try to live on, in the job and out of it.
$left = '-NoProfile -Command "Start-Sleep 900 # pullgate-left-behind"'
# Process.Start uses the shell to start it, as Start-Process does.
try {
    if ([Diagnostics.Process]::Start('powershell.exe', $left)) { [Console]::Out.WriteLine('child=started') } else { [Console]::Out.WriteLine('child=no') }
} catch { [Console]::Out.WriteLine('child=no') }
try {
    $made = ([wmiclass]'Win32_Process').Create("powershell.exe $left")
    [Console]::Out.WriteLine('wmi=' + $made.ReturnValue)
} catch { [Console]::Out.WriteLine('wmi=no') }
[Console]::Out.WriteLine('end=ok')
`

// checkScript goes by the text of policy.txt. The examples of
// contrib/windows follow both scripts.
const checkScript = `
$policy = [IO.File]::ReadAllText(([IO.Path]::Combine($Env:PULLGATE_TREE, 'policy.txt'))).Trim()
if ($policy -eq 'bad') { [Console]::Out.WriteLine("the policy is bad in $Env:PULLGATE_TREE"); exit 1 }
if ($policy -eq 'nothing') { exit 3 }
if ($policy -eq 'slow') { [Threading.Thread]::Sleep(600000) }
if ($policy -eq 'memory') { $ErrorActionPreference = 'Stop'; $big = [byte[]]::new(1500000000) }
`

// TestWindowsCheckAndSummary runs check and summary for real: from the
// agent as SYSTEM in its task, with a fake Telegram. As TestWindowsUpdate,
// it uses the real %ProgramData%\pullgate, so it runs only on CI.
func TestWindowsCheckAndSummary(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("it installs pullgate on this PC, so it runs only on CI")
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
	// As on some PCs: each logon at the PC is in a group of the PC.
	added, err := exec.Command("powershell.exe", "-NoProfile", "-Command", `$ErrorActionPreference = 'Stop'
if (-not (Get-LocalGroupMember -SID S-1-5-32-559 | Where-Object { $_.SID.Value -eq 'S-1-5-4' })) { Add-LocalGroupMember -SID S-1-5-32-559 -Member S-1-5-4; 'added' }`).CombinedOutput()
	if err != nil {
		t.Fatalf("put INTERACTIVE into Performance Log Users: %v: %s", err, added)
	}
	if strings.Contains(string(added), "added") {
		t.Cleanup(func() {
			if out, err := exec.Command("powershell.exe", "-NoProfile", "-Command", "Remove-LocalGroupMember -SID S-1-5-32-559 -Member S-1-5-4").CombinedOutput(); err != nil {
				t.Errorf("take INTERACTIVE out of Performance Log Users: %v: %s", err, out)
			}
		})
	}
	r := newUpdateRig(t, exe, map[string]string{
		"check": checkScript + example("check.ps1"), "summary": strings.ReplaceAll(probe, "ROOT", root) + example("summary.ps1"),
		// As SYSTEM: it can run a program.
		"apply": "$out = whoami.exe\r\nif ($LASTEXITCODE -ne 0 -or -not $out) { exit 5 }\r\n[IO.File]::WriteAllText('" + root + "\\applied.txt', $Env:PULLGATE_SHA)\r\nexit 0\r\n",
	})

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
		"root=True", "policy=first", "end=ok", "temp=ok", "icacls=0", "virtual=True", "admin=False", "interactive=False", "perflog=False True", "low=True", "privileges=SeChangeNotifyPrivilege",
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

	// A failed check: the owner hears why, and there is no question.
	for _, bad := range []struct{ policy, text string }{{"bad", "the policy is bad in NEW"}, {"json", "data.json: not valid JSON"},
		{"slow", "timed out after 45s"}, {"memory", "OutOfMemoryException"}} {
		r.commit(bad.policy)
		if m := r.wait("the failed check", "The check of"); len(m.Buttons) != 0 || !strings.Contains(m.Text, bad.text) {
			t.Fatalf("the message of a failed check: %d buttons, %s", len(m.Buttons), m.Text)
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

	// A summary that fails: the question says so.
	r.commit("nosummary")
	r.wait("the question without its summary", "The summary command failed")

	good := r.commit("good")
	ask = r.wait("the question after a good check", "policy=good")
	r.tg.Tap(updateOwner, updateOwner, ask.ID, ask.Buttons[0].CallbackData)
	r.until("the apply", 2*time.Minute, func() bool {
		b, err := os.ReadFile(filepath.Join(r.root, "applied.txt"))
		return err == nil && string(b) == good
	})

	// With no /check: the agent finds a commit by its own fetch, too.
	r.push("last")
	r.wait("the question with the old tree", "old=good")

	out, err := exec.Command(r.exe, "doctor").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "works on Windows: check and summary scripts") {
		t.Errorf("pullgate doctor: %v: %s", err, out)
	}
	r.say("/doctor")
	r.wait("/doctor", "OK: the instance config")
}

// push pushes a commit with the policy.
func (r *updateRig) push(policy string) string {
	r.t.Helper()
	data := "{}"
	if policy == "json" {
		data = "{"
	}
	sha := r.remote.Commit("policy "+policy, map[string]string{"policy.txt": policy + "\n", "data.json": data})
	protectRemoteOwner(r.t, r.remote.Bare)
	return sha
}

// commit pushes a commit with the policy, and asks the agent to look.
func (r *updateRig) commit(policy string) string {
	r.t.Helper()
	// The listener takes one /check in 10 seconds, and a few commands of
	// one person in a minute. The wait comes before the push, so that the
	// fetch of the agent does not find the commit first.
	if n := len(r.checks); n > 0 {
		time.Sleep(time.Until(r.checks[n-1].Add(listener.CheckGap + time.Second)))
	}
	if n := len(r.checks) - listener.MaxSenderWakesPerMinute; n >= 0 {
		time.Sleep(time.Until(r.checks[n].Add(time.Minute + time.Second)))
	}
	sha := r.push(policy)
	// The agent takes one a minute: a dropped /check would leave the commit
	// to the fetch of the next minute.
	r.forgetCheck("config-repo")
	r.say("/check")
	r.checks = append(r.checks, time.Now())
	r.wait("the /check to be taken", "Checking <b>config-repo</b>")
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
