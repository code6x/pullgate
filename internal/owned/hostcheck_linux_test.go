package owned

import (
	"slices"
	"testing"
)

// TestListenerHashLeavesOutHostCheck: the owner adds, edits and removes
// [host_check] by hand (DESIGN.md section 32), like [updates]; doctor
// checks its values, so it is not bootstrap drift.
func TestListenerHashLeavesOutHostCheck(t *testing.T) {
	base := "owner_id = 42\ninstances = [\"config-repo\"]\n"
	a, err := ListenerHash([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ListenerHash([]byte(base + "\n[host_check]\ncommand = [\"/usr/local/sbin/host-check\"]\ninterval = \"1h\"\n"))
	if err != nil || a != b {
		t.Fatalf("[host_check] changes the hash: %v", err)
	}
	// The same for the new form of a host whose baseline has the old
	// keys (DESIGN.md section 30).
	old := "owner_id = 4242\nchat_id = 4343\ninstances = [\"a\"]\n"
	moved := "instances = [\"a\"]\n\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\n[channel.settings]\nchat_id = 4343\n\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"4242\"\nupdate = true\n"
	h1, err1 := ListenerHash([]byte(old))
	hs, err2 := ListenerHashes([]byte(moved + "\n[host_check]\ncommand = [\"/usr/local/sbin/host-check\"]\n"))
	if err1 != nil || err2 != nil || !slices.Contains(hs, h1) {
		t.Fatalf("[host_check] changes the hash of the new form: %v %v", err1, err2)
	}
	c, _ := ListenerHash([]byte("owner_id = 43\ninstances = [\"config-repo\"]\n"))
	if c == a {
		t.Fatal("the hash must still see the other keys")
	}
}
