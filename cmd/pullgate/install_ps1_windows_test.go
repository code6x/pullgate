package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/verify/verifytest"
)

// psDriver loads the functions of install.ps1 that check a release, and
// runs Confirm-PullgateRelease, as install.ps1 runs it after the check of
// SHA256SUMS.
const psDriver = `param($Installer, $Archive, $Bundle, $Sha256, $Installed, $Gh)
$ErrorActionPreference = 'Stop'
$tokens = $null
$errors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($Installer, [ref]$tokens, [ref]$errors)
if ($errors.Count) { throw ($errors | Out-String) }
foreach ($name in 'Assert-PullgateTrustedFile', 'Assert-PullgateGh', 'Confirm-PullgateRelease') {
    $f = $ast.Find({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $node.Name -eq $name }, $true)
    if (-not $f) { throw "install.ps1 has no function $name" }
    . ([scriptblock]::Create($f.Extent.Text))
}
Confirm-PullgateRelease -Archive $Archive -Bundle $Bundle -Sha256 $Sha256 -Installed $Installed -Gh $Gh -Repo 'code6x/pullgate'
`

type psRig struct {
	t                     *testing.T
	gh, ghDir, pullgate   string
	archive, bundle, sum  string
	driver, installScript string
}

func newPSRig(t *testing.T, ghVersion string) *psRig {
	t.Helper()
	gh, dir := verifytest.FakeGH(t, ghVersion)
	r := &psRig{t: t, gh: gh, ghDir: dir, pullgate: filepath.Join(dir, "pullgate.exe")}
	// The installed pullgate.exe: this build, in the same folder of
	// Program Files, so only SYSTEM and Administrators can change it.
	if out, err := exec.Command("go", "build", "-o", r.pullgate, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	files := t.TempDir()
	r.archive = filepath.Join(files, "pullgate_0.99.0_windows_amd64.tar.gz")
	r.write(r.archive, []byte("a made-up archive"))
	h := sha256.Sum256([]byte("a made-up archive"))
	r.sum = hex.EncodeToString(h[:])
	r.bundle = filepath.Join(files, "pullgate_0.99.0.sigstore.json")
	r.write(r.bundle, verifytest.GHOutput(verifytest.GitHubClaims(selfupdate.ReleasePolicy, filepath.Base(r.archive), r.sum)))
	r.driver = filepath.Join(files, "driver.ps1")
	r.write(r.driver, []byte(psDriver))
	script, err := filepath.Abs(filepath.Join("..", "..", "install.ps1"))
	if err != nil {
		t.Fatal(err)
	}
	r.installScript = script
	return r
}

func (r *psRig) write(p string, b []byte) {
	r.t.Helper()
	if err := os.WriteFile(p, b, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// run runs the check with installed as the installed pullgate.exe.
func (r *psRig) run(installed string) (string, error) {
	r.t.Helper()
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", r.driver,
		"-Installer", r.installScript, "-Archive", r.archive, "-Bundle", r.bundle, "-Sha256", r.sum, "-Installed", installed, "-Gh", r.gh)
	// The CI shell is PowerShell 7: its PSModulePath would make Windows
	// PowerShell load the wrong modules (Get-Acl), so leave it out, as in a
	// Windows PowerShell console.
	for _, e := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(e), "PSMODULEPATH=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// ghArgs is what the fake gh got for its last check, or "" when it did
// not check.
func (r *psRig) ghArgs() string {
	b, err := os.ReadFile(filepath.Join(r.ghDir, "args"))
	if err != nil {
		return ""
	}
	return string(b)
}

// TestInstallPs1Update: with an installed pullgate.exe, install.ps1
// checks the archive with its verify-release, and never runs
// gh attestation verify itself (verify-gh adds --format json; install.ps1
// does not).
func TestInstallPs1Update(t *testing.T) {
	t.Run("a good archive passes", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		out, err := r.run(r.pullgate)
		if err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		if !strings.Contains(out, "(verify-release)") || !strings.Contains(out, "verified pullgate_0.99.0_windows_amd64.tar.gz") {
			t.Errorf("the output does not show verify-release:\n%s", out)
		}
		if args := r.ghArgs(); !strings.Contains(args, "--format\njson\n") {
			t.Errorf("gh did not run through verify-release: %q", args)
		}
	})
	t.Run("a changed archive is refused", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		r.write(r.archive, []byte("a changed archive"))
		out, err := r.run(r.pullgate)
		if err == nil || !strings.Contains(out, "the file changed after its check") || !strings.Contains(out, "The installed pullgate refused the release") {
			t.Fatalf("err %v, want a refusal:\n%s", err, out)
		}
		if args := r.ghArgs(); args != "" {
			t.Errorf("gh checked a changed archive: %q", args)
		}
	})
	t.Run("a wrong bundle is refused", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		r.write(r.bundle, verifytest.GHOutput(verifytest.GitHubClaims(selfupdate.ReleasePolicy, "pullgate_0.98.0_windows_amd64.tar.gz", r.sum)))
		out, err := r.run(r.pullgate)
		if err == nil || !strings.Contains(out, "The installed pullgate refused the release") {
			t.Fatalf("err %v, want a refusal:\n%s", err, out)
		}
		if args := r.ghArgs(); !strings.Contains(args, "--format\njson\n") {
			t.Errorf("gh did not run through verify-release: %q", args)
		}
	})
	t.Run("an archive that users can change is refused", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		icacls(t, r.archive)
		out, err := r.run(r.pullgate)
		if err == nil || !strings.Contains(out, "The installed pullgate refused the release") {
			t.Fatalf("err %v, want a refusal:\n%s", err, out)
		}
		if args := r.ghArgs(); args != "" {
			t.Errorf("gh checked an archive that users can change: %q", args)
		}
	})
	t.Run("an installed pullgate.exe that users can change stops it", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		icacls(t, r.pullgate)
		out, err := r.run(r.pullgate)
		if err == nil || !strings.Contains(out, "Users other than SYSTEM and Administrators can change "+r.pullgate) {
			t.Fatalf("err %v, want a stop:\n%s", err, out)
		}
		if args := r.ghArgs(); args != "" {
			t.Errorf("gh ran after all: %q", args)
		}
	})
	t.Run("an installed pullgate.exe without verify-release: gh checks it", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		// A program whose help does not list verify-release: the fake gh.
		b, err := os.ReadFile(r.gh)
		if err != nil {
			t.Fatal(err)
		}
		r.write(r.pullgate, b)
		out, err := r.run(r.pullgate)
		if err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		if !strings.Contains(out, "cannot check a release, so GitHub CLI checks it") || !strings.Contains(out, "GitHub CLI 2.106.1 at "+r.gh+" checks the release.") {
			t.Errorf("the output does not show the check of a first install:\n%s", out)
		}
		if args := r.ghArgs(); !strings.Contains(args, "attestation\nverify\n") || strings.Contains(args, "--format") {
			t.Errorf("install.ps1 did not run gh attestation verify itself: %q", args)
		}
	})
	t.Run("a Linux tarball is refused", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		linux := filepath.Join(filepath.Dir(r.archive), "pullgate_0.99.0_linux_amd64.tar.gz")
		if err := os.Rename(r.archive, linux); err != nil {
			t.Fatal(err)
		}
		r.archive = linux
		out, err := r.run(r.pullgate)
		if err == nil || !strings.Contains(out, "is not the name of the Windows archive") {
			t.Fatalf("err %v, want a refusal of a Linux tarball:\n%s", err, out)
		}
	})
	t.Run("another repository is refused", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		p := selfupdate.ReleasePolicy
		p.RepositoryID = "4242"
		r.write(r.bundle, verifytest.GHOutput(verifytest.GitHubClaims(p, filepath.Base(r.archive), r.sum)))
		if out, err := r.run(r.pullgate); err == nil {
			t.Fatalf("a bundle of another repository ID passed:\n%s", out)
		}
	})
}

// TestInstallPs1FirstInstall: with no installed pullgate.exe, install.ps1
// checks gh first: 2.93.0 or newer, and only SYSTEM and Administrators
// can change it. Then gh checks the archive.
func TestInstallPs1FirstInstall(t *testing.T) {
	t.Run("a good gh", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		out, err := r.run(filepath.Join(r.ghDir, "missing", "pullgate.exe"))
		if err != nil {
			t.Fatalf("%v:\n%s", err, out)
		}
		if !strings.Contains(out, "GitHub CLI 2.106.1 at "+r.gh+" checks the release.") {
			t.Errorf("the output does not name gh:\n%s", out)
		}
		args := r.ghArgs()
		if !strings.Contains(args, "attestation\nverify\n") || strings.Contains(args, "--format") || !strings.Contains(args, "--deny-self-hosted-runners\n") {
			t.Errorf("install.ps1 did not run gh attestation verify itself: %q", args)
		}
	})
	t.Run("a gh that is too old", func(t *testing.T) {
		r := newPSRig(t, "2.45.0")
		out, err := r.run(filepath.Join(r.ghDir, "missing", "pullgate.exe"))
		if err == nil || !strings.Contains(out, "is gh 2.45.0, older than 2.93.0") {
			t.Fatalf("err %v, want a refusal of an old gh:\n%s", err, out)
		}
		if args := r.ghArgs(); args != "" {
			t.Errorf("an old gh checked the release: %q", args)
		}
	})
	t.Run("a gh that users can change", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		icacls(t, r.gh)
		out, err := r.run(filepath.Join(r.ghDir, "missing", "pullgate.exe"))
		if err == nil || !strings.Contains(out, "Users other than SYSTEM and Administrators can change "+r.gh) {
			t.Fatalf("err %v, want a refusal of a gh that users can change:\n%s", err, out)
		}
		if args := r.ghArgs(); args != "" {
			t.Errorf("a gh that users can change checked the release: %q", args)
		}
	})
	t.Run("a gh in a folder of the user", func(t *testing.T) {
		r := newPSRig(t, "2.106.1")
		b, err := os.ReadFile(r.gh)
		if err != nil {
			t.Fatal(err)
		}
		r.gh = filepath.Join(t.TempDir(), "gh.exe")
		r.write(r.gh, b)
		if out, err := r.run(filepath.Join(r.ghDir, "missing", "pullgate.exe")); err == nil {
			t.Fatalf("a gh in a folder of the user was used:\n%s", out)
		}
	})
}

// icacls lets the group Users change the file p.
func icacls(t *testing.T, p string) {
	t.Helper()
	if out, err := exec.Command("icacls", p, "/grant", "*S-1-5-32-545:(M)").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v: %s", err, out)
	}
}
