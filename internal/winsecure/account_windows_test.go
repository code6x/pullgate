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
