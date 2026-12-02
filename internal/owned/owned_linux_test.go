package owned

import "testing"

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
