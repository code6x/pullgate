package config

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/winsecure"
)

func TestWindowsPolicy(t *testing.T) {
	base := strings.Join([]string{
		"[repo]",
		"url = 'C:\\ProgramData\\pullgate\\example.git'",
		"[commands]",
		"apply = ['C:\\ProgramData\\pullgate\\apply.ps1', 'example argument']",
	}, "\n")
	for _, text := range []string{base, base + "\ncheck = ['C:\\ProgramData\\pullgate\\check.ps1']\nsummary = ['C:\\ProgramData\\pullgate\\summary.ps1', 'argument']"} {
		if _, err := Parse("example.toml", "example", []byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	for _, text := range []string{
		"mode = 'auto'\n" + base,
		base + "\ncheck = ['C:\\ProgramData\\pullgate\\check.exe']",
		base + "\nsummary = ['summary.ps1']",
		strings.ReplaceAll(base, "apply.ps1", "apply.exe"),
	} {
		if _, err := Parse("example.toml", "example", []byte(text)); err == nil {
			t.Fatal("invalid Windows config was accepted")
		}
	}
}

func TestWindowsRefusesGitHub(t *testing.T) {
	text := strings.Join([]string{
		"[repo]",
		"url = 'C:\\ProgramData\\pullgate\\example.git'",
		"[commands]",
		"apply = ['C:\\ProgramData\\pullgate\\apply.ps1']",
		"[github]",
		"repository = 'owner/config-repo'",
		"environment = 'example-host'",
		"token_file = 'C:\\ProgramData\\pullgate\\example.github-token'",
	}, "\n")
	_, err := Parse("example.toml", "example", []byte(text))
	if err == nil || !strings.Contains(err.Error(), "only on Linux") {
		t.Fatalf("[github] must be refused on Windows: %v", err)
	}
}

func TestWindowsToken(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "protected")
	if err := winsecure.Mkdir(dir); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "bot-token.dpapi")
	cfg := Listener{TokenFile: tokenFile}
	f, err := winsecure.CreateExclusive(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	var suffix [24]byte
	rand.Read(suffix[:])
	token := []byte("12345:" + hex.EncodeToString(suffix[:]))
	blob, err := winsecure.ProtectToken(token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(blob); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := cfg.ReadToken(0)
	if err != nil || got != string(token) {
		t.Fatal("could not read protected token")
	}
	if err := os.WriteFile(tokenFile, token, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ReadToken(0); err == nil {
		t.Fatal("read a plaintext bot token")
	}
}

func TestWindowsRefusesTheCheckSandbox(t *testing.T) {
	base := strings.Join([]string{
		"[repo]",
		"url = 'C:\\ProgramData\\pullgate\\example.git'",
		"[commands]",
		"apply = ['C:\\ProgramData\\pullgate\\apply.ps1']",
	}, "\n")
	for _, extra := range []string{"check_sandbox = 'default'", "check_sandbox = 'systemd'", "check_sandbox = 'systemd'\ncheck_network = true", "check_sandbox = 'systemd'\ncheck_memory = '1G'", "check_sandbox = 'systemd'\ncheck_tasks = 64", "check_network = false"} {
		_, err := Parse("example.toml", "example", []byte(base+"\n"+extra))
		if err == nil || !strings.Contains(err.Error(), "check_") {
			t.Errorf("%q: accepted on Windows: %v", extra, err)
		}
	}
}

func TestWindowsRefusesDrift(t *testing.T) {
	text := strings.Join([]string{
		"[repo]",
		"url = 'C:\\ProgramData\\pullgate\\example.git'",
		"[commands]",
		"apply = ['C:\\ProgramData\\pullgate\\apply.ps1']",
		"drift = ['C:\\ProgramData\\pullgate\\drift.ps1']",
	}, "\n")
	_, err := Parse("example.toml", "example", []byte(text))
	if err == nil || !strings.Contains(err.Error(), "only on Linux") {
		t.Fatalf("drift must be refused on Windows: %v", err)
	}
}

func TestWindowsRefusesReboot(t *testing.T) {
	text := strings.Join([]string{
		"[repo]",
		"url = 'C:\\ProgramData\\pullgate\\example.git'",
		"[commands]",
		"apply = ['C:\\ProgramData\\pullgate\\apply.ps1']",
		"reboot = ['C:\\Windows\\System32\\shutdown.exe', '/r']",
	}, "\n")
	_, err := Parse("example.toml", "example", []byte(text))
	if err == nil || !strings.Contains(err.Error(), "[commands] reboot") || !strings.Contains(err.Error(), "only on Linux") {
		t.Fatalf("reboot must be refused on Windows: %v", err)
	}
}

func TestWindowsRefusesPromotion(t *testing.T) {
	text := strings.Join([]string{
		"[repo]",
		"url = 'C:\\ProgramData\\pullgate\\example.git'",
		"[commands]",
		"apply = ['C:\\ProgramData\\pullgate\\apply.ps1']",
		"[promotion]",
		"from = 'test-host'",
	}, "\n")
	_, err := Parse("example.toml", "example", []byte(text))
	if err == nil || !strings.Contains(err.Error(), "[promotion]") {
		t.Fatalf("[promotion] must be refused on Windows: %v", err)
	}
}
