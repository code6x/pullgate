package owned

import (
	"slices"
	"testing"
)

// TestListenerHashAndReboot: the owner edits [reboot] by hand (DESIGN.md
// section 33), so it is not bootstrap drift. The new form with the owner's
// reboot = true, as doctor and bootstrap write it, still matches a
// baseline of the old keys; reboot = false, or another approver with the
// flag, does not.
func TestListenerHashAndReboot(t *testing.T) {
	base := "owner_id = 42\ninstances = [\"config-repo\"]\n"
	a, _ := ListenerHash([]byte(base))
	b, err := ListenerHash([]byte(base + "\n[reboot]\ncommand = [\"/usr/bin/systemctl\", \"reboot\"]\nnotice = true\n"))
	if err != nil || a != b {
		t.Fatalf("[reboot] changes the hash: %v", err)
	}
	old := "owner_id = 4242\nchat_id = 4343\ninstances = [\"a\"]\n"
	h1, _ := ListenerHash([]byte(old))
	moved := "instances = [\"a\"]\n\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\n[channel.settings]\nchat_id = 4343\n\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"4242\"\nupdate = true\n"
	for _, tt := range []struct {
		extra string
		same  bool
	}{
		{"", true},
		{"reboot = true\n", true},
		{"reboot = false\n", false},
		{"reboot = true\nother = 1\n", false},
		{"reboot = true\n\n[[approver]]\nname = \"second-admin\"\nchannel = \"telegram\"\nid = \"123456789\"\nreboot = true\n", false},
	} {
		hs, err := ListenerHashes([]byte(moved + tt.extra))
		if err != nil || slices.Contains(hs, h1) != tt.same {
			t.Errorf("%q: matches the old keys %v, want %v (%v)", tt.extra, slices.Contains(hs, h1), tt.same, err)
		}
	}
}
