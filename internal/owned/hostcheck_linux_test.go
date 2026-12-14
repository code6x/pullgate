package owned

import "testing"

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
	c, _ := ListenerHash([]byte("owner_id = 43\ninstances = [\"config-repo\"]\n"))
	if c == a {
		t.Fatal("the hash must still see the other keys")
	}
}
