package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// An owner may paste the secret itself where the path of its file belongs.
// The error goes to the journal, so it never shows the value.
func TestAPastedSecretIsNotInTheError(t *testing.T) {
	secret := "1234567:" + strings.Repeat("x", 35) // made up
	check := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "Fix: ") || !strings.Contains(err.Error(), "is not a clean absolute path") {
			t.Fatalf("%s: %v, want a refusal that names the key", what, err)
		}
		if strings.Contains(err.Error(), secret[:12]) {
			t.Fatalf("%s: the error shows the value", what)
		}
	}
	_, err := loadL(t, strings.Replace(newForm, "/etc/pullgate/bot-token", secret, 1))
	check("channel", err)
	_, err = loadL(t, "owner_id = 111\nchat_id = 42\ninstances = [\"a\"]\ntoken_file = \""+secret+"\"\n")
	check("old token_file", err)
	_, err = Load(write(t, good+"\n[[sink]]\nname = \"hooks\"\nplugin = \"code6x.pullgate/sink-http\"\nsecret_file = \""+secret+"\"\n", 0o600), "x", uid())
	check("sink", err)
	_, err = Load(write(t, good+"\n[github]\nrepository = \"owner/config-repo\"\nenvironment = \"example-host\"\ntoken_file = \""+secret+"\"\n", 0o600), "x", uid())
	check("github", err)
}

// The deploy key itself where its path belongs: all lines of it.
func TestAPastedDeployKeyIsNotInTheError(t *testing.T) {
	pem := "-----BEGIN MADE UP KEY-----\nQQQQ/QQQQ\n-----END MADE UP KEY-----\n"
	for _, v := range []string{pem, "QQQQ"} {
		_, err := Load(write(t, strings.Replace(good, "\"/etc/pullgate/x.key\"", fmt.Sprintf("%q", v), 1), 0o600), "x", uid())
		if err == nil || !strings.Contains(err.Error(), "[repo] deploy_key: it is not a clean absolute path") || !strings.Contains(err.Error(), "Fix: ") {
			t.Fatalf("%v", err)
		}
		if strings.Contains(err.Error(), "QQQQ") || strings.Contains(err.Error(), "MADE UP") {
			t.Fatal("the error shows the value")
		}
	}
}

// A secret without its quotes: the TOML decoder would repeat it.
func TestNoValueInATOMLError(t *testing.T) {
	for _, v := range []string{"Qorrecthorse", "Qorrect'horse", "Qorrect\"horse", "0Q12", "+Q", "12Q", "1234567:Qxx", "'Q\n", "\"Q\n", "\"\\uQQQQ\"", "1e", "0b1Q", "-0x1Q", "1_Q", "tQue", "1979-05-27Q", "2979-15-37", "01234", "1__2", "1.", "99999999999999999999", "123e45678", "\"\\UQQQQQQQQ\"", "[\nQQQQ=\n]", "1\nQQQQQQQQ=\n", "1\n" + strings.Repeat("a1", 16) + "=\n"} {
		for _, key := range []string{"token_file", "owner_id"} {
			_, err := loadL(t, "instances = [\"a\"]\n"+key+" = "+v+"\n")
			if err == nil || !strings.Contains(err.Error(), "listener.toml: toml: line ") || !strings.Contains(err.Error(), "Fix: ") {
				t.Fatalf("%s = %s: %v, want the line", key, v, err)
			}
			if len(v) > 3 && strings.Contains(err.Error(), v) || strings.Contains(err.Error(), "Qorrect") || strings.Contains(err.Error(), "QQ") || strings.Contains(err.Error(), "a1a1") || strings.Contains(err.Error(), "horse") {
				t.Errorf("the error shows the value %s: %v", v, err)
			}
		}
	}
	// What is no value stays: it says how to correct the file.
	for body, want := range map[string]string{
		"[a = 1\n":         `expected '.' or ']' to end table name, but got '=' instead`,
		"a = 1\na = 2\n":   "Key 'a' has already been defined",
		"a = \"x\nb = 1\n": "strings cannot contain newlines",
		"a = [1 2]\n":      "expected a comma (',') or array terminator (']'), but got '2'",
		"a = \"\"\"x":      `expected '"""'`,
	} {
		var v map[string]any
		_, err := toml.Decode(body, &v)
		if got := TOMLError(err); got == nil || !strings.Contains(got.Error(), want) {
			t.Errorf("%q: %v, want %q", body, got, want)
		}
	}
	other := fmt.Errorf("not of the decoder: \"x\"")
	if got := TOMLError(other); got.Error() != other.Error() {
		t.Error("another error must stay as it is")
	}
}
