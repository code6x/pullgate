package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/testgit"
)

// TestHostCheckTable: [host_check] of listener.toml (DESIGN.md section
// 32): the defaults, and each bad value and unknown key refused.
func TestHostCheckTable(t *testing.T) {
	d := testgit.PrivateDir(t)
	p := filepath.Join(d, "listener.toml")
	body := "owner_id = 1\nchat_id = 1\ninstances = [\"a\"]\n[host_check]\n"
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body+s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("command = [\"/usr/local/sbin/host-check\"]\n")
	c, err := LoadListenerForUpdate(p, uid())
	if err != nil {
		t.Fatal(err)
	}
	h := c.HostCheck
	if h == nil || h.Timeout.Duration != 2*time.Minute || h.Interval != "1h" || h.Every != time.Hour || h.NoticesPerDay != 3 {
		t.Fatalf("the defaults: %+v", h)
	}
	write("command = [\"/usr/local/sbin/host-check\"]\ninterval = \"off\"\ntimeout = \"25m\"\nnotices_per_day = 1\n")
	if c, err = LoadListenerForUpdate(p, uid()); err != nil || c.HostCheck.Every != 0 {
		t.Fatalf("interval off: %+v %v", c, err)
	}
	for _, bad := range []string{
		"",
		"command = []",
		"command = [\"host-check\"]",
		"command = [\"/usr/local/sbin/../sbin/host-check\"]",
		"command = [\"/x\"]\ntimeout = \"26m\"",
		"command = [\"/x\"]\ntimeout = \"10ms\"",
		"command = [\"/x\"]\ninterval = \"1m\"",
		"command = [\"/x\"]\ninterval = \"200h\"",
		"command = [\"/x\"]\ninterval = \"never\"",
		"command = [\"/x\"]\nnotices_per_day = -1",
		"command = [\"/x\"]\nheartbeat_url_file = \"heartbeat-url\"",
		"command = [\"/x\"]\nheartbeat_url_file = \"https://monitor.example.invalid/ping/EXAMPLE\"",
		"command = [\"/x\"]\nheartbeat_url_file = \"/etc/pullgate/heartbeat-url\"\nheartbeat_fail_url_file = \"https://monitor.example.invalid/ping/EXAMPLE/fail\"",
		"command = [\"/x\"]\nheartbeat_fail_url_file = \"/etc/pullgate/heartbeat-fail-url\"",
		"command = [\"/x\"]\nheartbeat_url = \"https://monitor.example.invalid/ping/EXAMPLE\"",
		"command = [\"/x\"]\nInterval = \"1h\"",
	} {
		write(bad + "\n")
		_, err := LoadListenerForUpdate(p, uid())
		if err == nil {
			t.Errorf("%q: accepted", bad)
			continue
		}
		if strings.Contains(err.Error(), "EXAMPLE") {
			t.Errorf("%q: the error shows the value: %v", bad, err)
		}
	}
}

// TestHostCheckFiles: the program is a gate file; each URL file is a
// private file of root with one https URL. No error shows the URL.
func TestHostCheckFiles(t *testing.T) {
	d := testgit.PrivateDir(t)
	prog := filepath.Join(d, "host-check")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	url := filepath.Join(d, "heartbeat-url")
	h := &HostCheck{Command: []string{prog}, HeartbeatURLFile: url}
	writeURL := func(s string, mode os.FileMode) {
		t.Helper()
		_ = os.Remove(url)
		if err := os.WriteFile(url, []byte(s), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(url, mode); err != nil {
			t.Fatal(err)
		}
	}
	writeURL("https://monitor.example.invalid/ping/EXAMPLE\n", 0o600)
	if err := h.CheckFiles(uid()); err != nil {
		t.Fatal(err)
	}
	u, err := ReadHeartbeatURL(url, uid())
	if err != nil || u.String() != "https://monitor.example.invalid/ping/EXAMPLE" {
		t.Fatalf("%v %v", u, err)
	}
	for name, tc := range map[string]struct {
		s    string
		mode os.FileMode
	}{
		"others can read": {"https://monitor.example.invalid/ping/EXAMPLE", 0o640},
		"http":            {"http://monitor.example.invalid/ping/EXAMPLE", 0o600},
		"empty":           {"\n", 0o600},
		"two":             {"https://monitor.example.invalid/ping/EXAMPLE https://monitor.example.invalid/ping/EXAMPLE", 0o600},
		"user info":       {"https://u:EXAMPLE@monitor.example.invalid/ping", 0o600},
		"fragment":        {"https://monitor.example.invalid/ping#EXAMPLE", 0o600},
		"no host":         {"https:///ping/EXAMPLE", 0o600},
		"bad":             {"https://monitor.example.invalid/%zzEXAMPLE", 0o600},
	} {
		writeURL(tc.s, tc.mode)
		err := h.CheckFiles(uid())
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), "EXAMPLE") || strings.Contains(err.Error(), "monitor.example") {
			t.Errorf("%s: the error shows the URL: %v", name, err)
		}
	}
	writeURL("https://monitor.example.invalid/ping/EXAMPLE", 0o600)
	link := filepath.Join(d, "link")
	if err := os.Symlink(url, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadHeartbeatURL(link, uid()); err == nil {
		t.Error("a symlink was read")
	}
	if err := os.Chmod(prog, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := h.CheckFiles(uid()); err == nil || !strings.Contains(err.Error(), "host_check.command") {
		t.Fatalf("a program that others can write: %v", err)
	}
}
