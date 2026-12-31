package config

import (
	"errors"
	"testing"
)

// A number over 32 bits would be cut: 4294967296 is root for the kernel.
func TestParseID(t *testing.T) {
	for s, want := range map[string]int{"0": 0, "1": 1, "1000": 1000, "4294967294": 4294967294} {
		if n, err := ParseID(s); err != nil || n != want {
			t.Errorf("%q: %d %v", s, n, err)
		}
	}
	for _, s := range []string{"", "x", "-1", "-2", "4294967295", "4294967296", "4294968296", "8589934592", "+1000", "1_000", "99999999999999999999", "1000 ", "0x10"} {
		if n, err := ParseID(s); err == nil || n != 0 || !errors.Is(err, ErrID) {
			t.Errorf("%q: %d %v, want a refusal", s, n, err)
		}
	}
}
