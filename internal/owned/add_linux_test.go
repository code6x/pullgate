package owned

import "testing"

// TestListenerHashAndAdd: the owner edits [add] by hand (DESIGN.md
// section 34), for example to turn the opt-in telegram on, so it is not
// bootstrap drift; another change still is.
func TestListenerHashAndAdd(t *testing.T) {
	base := "owner_id = 42\ninstances = [\"config-repo\"]\n"
	a, _ := ListenerHash([]byte(base))
	b, err := ListenerHash([]byte(base + "\n[add]\ntest_server = true\ntelegram = true\ntelegram_allow = [{ repo = \"example-org/example-recipe\" }]\n"))
	if err != nil || a != b {
		t.Fatalf("[add] changes the hash: %v", err)
	}
	hs, err := ListenerHashes([]byte(base + "\n[add]\ntelegram = true\n"))
	if err != nil || len(hs) == 0 || hs[0] != a {
		t.Fatalf("ListenerHashes with [add]: %v %v", hs, err)
	}
	c, _ := ListenerHash([]byte("owner_id = 43\ninstances = [\"config-repo\"]\n\n[add]\ntelegram = true\n"))
	if c == a {
		t.Fatal("another owner must change the hash")
	}
}
