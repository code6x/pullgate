//go:build linux

// Package ghkeeptest makes a host for the rule of ghkeep in a test
// folder: a gh of the host and a kept copy of the pinned gh, as fakes.
package ghkeeptest

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/code6x/pullgate/internal/ghkeep"
)

// Script is a fake gh that prints the version v and then runs body.
func Script(v, body string) string {
	return "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'gh version " + v + " (2026-01-01)'; exit 0; fi\n" + body + "\n"
}

// Rule returns a rule whose host gh and kept folder are in dir (a
// folder that only the test user can change), for the test user. Neither
// gh is there yet.
func Rule(t *testing.T, dir string) ghkeep.Rule {
	t.Helper()
	for _, d := range []string{filepath.Join(dir, "bin"), filepath.Join(dir, "keep")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return ghkeep.Rule{HostGH: filepath.Join(dir, "bin", "gh"), Dir: filepath.Join(dir, "keep"), UID: uint32(os.Getuid())} //nolint:gosec // a uid fits
}

// Host writes script as the host's gh.
func Host(t *testing.T, r ghkeep.Rule, script string) {
	t.Helper()
	if err := os.WriteFile(r.HostGH, []byte(script), 0o755); err != nil { //nolint:gosec // a test program
		t.Fatal(err)
	}
}

// Keep writes script as the kept pinned gh, with its SHA-256 recorded, as
// install.sh keeps it. It returns the path of the kept gh.
func Keep(t *testing.T, r ghkeep.Rule, script string) string {
	t.Helper()
	dir := filepath.Join(r.Dir, ghkeep.Version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte(script), 0o755); err != nil { //nolint:gosec // a test program
		t.Fatal(err)
	}
	sum := fmt.Sprintf("%x\n", sha256.Sum256([]byte(script)))
	if err := os.WriteFile(filepath.Join(dir, "gh.sha256"), []byte(sum), 0o644); err != nil { //nolint:gosec // a test file
		t.Fatal(err)
	}
	return gh
}
