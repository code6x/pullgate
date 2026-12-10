package owned

import (
	"slices"
	"strings"
	"testing"
)

// The baseline keeps this hash across pullgate updates. If a new TOML
// library writes the file in another way, this test fails, so every host
// does not report drift after an update.
func TestListenerHashIsStable(t *testing.T) {
	h, err := ListenerHash([]byte("# c\nowner_id = 42\ninstances = [\"config-repo\"]\n\n[updates]\ncheck = false\n"))
	if err != nil || h != "dfb204e650f8e457cee1936e20229ae8a76aa2036039141313387a2ea073060d" {
		t.Fatalf("the listener hash changed (%v): keep the old one or migrate the baseline", err)
	}
	if _, err := ListenerHash([]byte("not = = toml")); err == nil {
		t.Fatal("invalid TOML must not get a hash")
	}
}

// TestListenerHashOfTheNewForm: the move from the old keys to the
// [[channel]] and [[approver]] that doctor prints is not drift
// (DESIGN.md section 30); another ID still is.
func TestListenerHashOfTheNewForm(t *testing.T) {
	old := "owner_id = 4242\nchat_id = 4343\ninstances = [\"a\"]\napi_url = \"https://api.telegram.org\"\n"
	moved := "instances = [\"a\"]\n\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\n[channel.settings]\napi_url = \"https://api.telegram.org\"\nchat_id = 4343\n\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"4242\"\nupdate = true\n"
	h1, err1 := ListenerHash([]byte(old))
	hs, err2 := ListenerHashes([]byte(moved))
	if err1 != nil || err2 != nil || !slices.Contains(hs, h1) {
		t.Fatalf("the new form must match the baseline of the old one: %v %v", err1, err2)
	}
	for _, bad := range []string{
		strings.Replace(moved, `id = "4242"`, `id = "666"`, 1),
		strings.Replace(moved, `chat_id = 4343`, `chat_id = 666`, 1),
		strings.Replace(moved, `update = true`, `update = false`, 1),
		moved + "\n[[approver]]\nname = \"other\"\nchannel = \"telegram\"\nid = \"666\"\n",
	} {
		hs, err := ListenerHashes([]byte(bad))
		if err != nil || slices.Contains(hs, h1) {
			t.Fatalf("a change of who may approve is drift:\n%s", bad)
		}
	}
	if hs, _ := ListenerHashes([]byte(old)); len(hs) != 1 || hs[0] != h1 {
		t.Fatal("the old form has its own hash only")
	}
}
