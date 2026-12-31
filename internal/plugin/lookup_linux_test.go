package plugin

import (
	"errors"
	"os/user"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
)

// The user database can hold a number that the kernel would cut to 32 bits:
// 4294967296 would run a plugin as root.
func TestLookupRefusesAnIDOutOfRange(t *testing.T) {
	old := lookupUser
	t.Cleanup(func() { lookupUser = old })
	for _, c := range []struct {
		uid, gid string
		good     bool
	}{
		{"4294967296", "1000", false},
		{"1000", "4294967296", false},
		{"4294967295", "1000", false},
		{"1000", "-1", false},
		{"1000", "1001", true},
	} {
		lookupUser = func(name string) (*user.User, error) {
			return &user.User{Username: name, Uid: c.uid, Gid: c.gid}, nil
		}
		uid, gid, err := Rules{}.lookup("pullgate-tool")
		if (err == nil) != c.good || (c.good && (uid != 1000 || gid != 1001)) || (err != nil && !errors.Is(err, config.ErrID)) {
			t.Errorf("%s:%s: %d:%d %v", c.uid, c.gid, uid, gid, err)
		}
	}
}

// The user is there, so the error must not say "make the user".
func TestTheFixForAnIDOutOfRange(t *testing.T) {
	old := lookupUser
	t.Cleanup(func() { lookupUser = old })
	lookupUser = func(name string) (*user.User, error) {
		return &user.User{Username: name, Uid: "4294967296", Gid: "1000"}, nil
	}
	p := &Entry{ID: "example.tools/one", Type: "testkind", User: "pullgate-tool"}
	_, err := p.UserFor("read", Rules{ListenerUser: "pullgate"})
	if err == nil || strings.Count(err.Error(), "Fix: ") != 1 || !strings.Contains(err.Error(), config.FixID) {
		t.Fatalf("%v", err)
	}
	lookupUser = func(name string) (*user.User, error) { return nil, user.UnknownUserError(name) }
	if _, err = p.UserFor("read", Rules{ListenerUser: "pullgate"}); err == nil || !strings.Contains(err.Error(), "Fix: make the user (useradd --system pullgate-tool)") {
		t.Fatalf("%v", err)
	}
}
