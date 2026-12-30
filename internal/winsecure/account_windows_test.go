package winsecure

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestAccountNeedsSystem: no other user gets a token. The account itself is
// tested as SYSTEM by TestWindowsCheckAndSummary.
func TestAccountNeedsSystem(t *testing.T) {
	if a, err := NewAccount(); err == nil || !strings.Contains(err.Error(), "not SYSTEM") {
		if a != nil {
			_ = a.Close()
		}
		t.Fatalf("NewAccount: %v", err)
	}
}

// group makes a group of a token.
func group(t *testing.T, sid string, attributes uint32) windows.SIDAndAttributes {
	t.Helper()
	s, err := windows.StringToSid(sid)
	if err != nil {
		t.Fatal(err)
	}
	return windows.SIDAndAttributes{Sid: s, Attributes: attributes}
}

// TestPlainGroup: a group of the PC counts, unless it only denies.
func TestPlainGroup(t *testing.T) {
	for s, want := range map[string]bool{
		"S-1-1-0": true, "S-1-2-0": true, "S-1-5-11": true, "S-1-5-15": true, "S-1-5-32-545": true, "S-1-5-64-10": true,
		virtualDomainSID: true, virtualDomainSID + "-0": true, virtualDomainSID + "-1": false,
		// CONSOLE LOGON, NETWORK, BATCH, INTERACTIVE, SERVICE, REMOTE INTERACTIVE LOGON.
		"S-1-2-1": false, "S-1-5-2": false, "S-1-5-3": false, "S-1-5-4": false, "S-1-5-6": false, "S-1-5-14": false,
		// Local accounts, and those that are administrators; Administrators, Performance Log Users.
		"S-1-5-113": false, "S-1-5-114": false, "S-1-5-32-544": false, "S-1-5-32-559": false,
	} {
		if got := plainGroup(group(t, s, windows.SE_GROUP_MANDATORY|windows.SE_GROUP_ENABLED)); got != want {
			t.Errorf("%s: %v, want %v", s, got, want)
		}
		// Not enabled now is no reason to accept it: a program can enable it.
		if got := plainGroup(group(t, s, 0)); got != want {
			t.Errorf("%s, not enabled: %v, want %v", s, got, want)
		}
		if !plainGroup(group(t, s, windows.SE_GROUP_USE_FOR_DENY_ONLY)) {
			t.Errorf("%s, that only denies, is refused", s)
		}
	}
	// The mark of the logon SID has two bits; one of them alone is another mark.
	for attributes, want := range map[uint32]bool{0xC0000000: true, 0x40000000: false, 0x80000000: false} {
		if got := plainGroup(group(t, "S-1-5-4", attributes)); got != want {
			t.Errorf("attributes %#x: %v, want %v", attributes, got, want)
		}
	}
}

func TestCheckGroups(t *testing.T) {
	const on = windows.SE_GROUP_MANDATORY | windows.SE_GROUP_ENABLED
	users := group(t, "S-1-5-32-545", on)
	low := group(t, "S-1-16-4096", windows.SE_GROUP_INTEGRITY)
	for name, c := range map[string]struct {
		groups []windows.SIDAndAttributes
		want   string
	}{
		"good":                   {[]windows.SIDAndAttributes{users, low}, ""},
		"only denies":            {[]windows.SIDAndAttributes{users, group(t, "S-1-5-32-559", windows.SE_GROUP_USE_FOR_DENY_ONLY), low}, ""},
		"a group of the PC":      {[]windows.SIDAndAttributes{users, group(t, "S-1-5-32-559", on), low}, "in the group S-1-5-32-559"},
		"a group, not enabled":   {[]windows.SIDAndAttributes{users, low, group(t, "S-1-5-32-559", 0)}, "in the group S-1-5-32-559"},
		"medium integrity":       {[]windows.SIDAndAttributes{users, group(t, "S-1-16-8192", windows.SE_GROUP_INTEGRITY)}, "integrity S-1-16-8192"},
		"no integrity":           {[]windows.SIDAndAttributes{users}, "no integrity"},
		"no groups, so no level": {nil, "no integrity"},
	} {
		err := checkGroups(c.groups)
		if (c.want == "" && err != nil) || (c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want))) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// TestAccountCheck: a token with more rights is refused: the one of this
// test is another user, with groups and privileges.
func TestAccountCheck(t *testing.T) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = token.Close() }()
	other, err := windows.StringToSid("S-1-5-111-1-2-3-4-5")
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Account{Token: token, SID: other}).check(); err == nil {
		t.Fatal("the token of another user is accepted")
	}
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Account{Token: token, SID: user.User.Sid}).check(); err == nil {
		t.Fatal("a token with the rights of an administrator is accepted")
	}
	if n, err := killUser(other); err != nil || n != 0 {
		t.Fatalf("killUser: %d, %v", n, err)
	}
}
