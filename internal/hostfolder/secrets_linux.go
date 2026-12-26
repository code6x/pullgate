package hostfolder

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// secretForms are the forms of well-known secrets. They are looked for in
// the whole text of a file: a secret in a comment is in git too.
var secretForms = []struct {
	name string
	re   *regexp.Regexp
}{
	{"a Telegram bot token", regexp.MustCompile(`\b[0-9]{6,20}:[A-Za-z0-9_-]{30,}`)},
	{"a GitHub token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)},
	{"a GitLab token", regexp.MustCompile(`\bgl(?:pat|dt|rt|cbt|ptt|ft|soat|imt|agent|oas)-[A-Za-z0-9_-]{20,}`)},
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY|\bAGE-SECRET-KEY-`)},
	{"a Slack token", regexp.MustCompile(`\bxox[a-z]-[A-Za-z0-9-]{10,}|\bxapp-[A-Za-z0-9-]{10,}`)},
	{"an AWS key", regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)},
	{"an API key", regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`)},
	{"a webhook URL", regexp.MustCompile(`(?i)hooks\.slack\.com/services/|discord(?:app)?\.com/api/webhooks/`)},
	{"a heartbeat URL", regexp.MustCompile(`(?i)\bhc-ping\.com/[0-9a-z]`)},
	{"a URL with a password", regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/"'@:]*:[^\s/"'@]+@`)},
	{"a URL with a token", regexp.MustCompile(`(?i)\bhttps?://[^\s/"'@]+@`)},
}

var (
	// secretNameRE is a key that holds a secret, by its name.
	secretNameRE = regexp.MustCompile(`(?:^|_)(?:token|secret|password|passwd|passphrase|pass|pwd|credentials?|auth|authorization|bearer|key|apikey)$`)
	opaqueRE     = regexp.MustCompile(`[A-Za-z0-9_-]{32,}`)
	upperRE      = regexp.MustCompile(`[A-Z]`)
	lowerRE      = regexp.MustCompile(`[a-z]`)
	digitRE      = regexp.MustCompile(`[0-9]`)
)

// writable are folders where other users can write or that do not outlive
// a boot: no file of root belongs there.
var writable = []string{"/tmp", "/var/tmp", "/dev", "/proc", "/sys", "/home", "/run/user"}

// secrets finds what must not be in git, and paths of secrets that are
// not a good path of root. The errors name the key, never the value.
func secrets(file string, b []byte) []error {
	for _, f := range secretForms {
		if loc := f.re.FindIndex(b); loc != nil {
			line := 1 + strings.Count(string(b[:loc[0]]), "\n")
			return []error{fmt.Errorf("%s: line %d looks like %s; it is not shown. A secret never goes in git: everybody who can read the repo has it now. Fix: make a new secret, put it in a file of root on the host, and write only the path of that file here", file, line, f.name)}
		}
	}
	if !strings.HasSuffix(file, ".toml") {
		return nil
	}
	var t map[string]any
	if _, err := toml.Decode(string(b), &t); err != nil {
		// Not the text of the error: it may show a value.
		var pe toml.ParseError
		if errors.As(err, &pe) {
			return []error{fmt.Errorf("%s: line %d is not good TOML. Fix: correct it (a text needs quotes)", file, pe.Position.Line)}
		}
		return []error{fmt.Errorf("%s: it is not good TOML. Fix: correct it", file)}
	}
	w := &walker{file: file}
	w.table("", t)
	return w.errs
}

// walker looks at each value of a TOML file.
type walker struct {
	file string
	errs []error
}

func (w *walker) secret(key string) {
	w.errs = append(w.errs, fmt.Errorf("%s: %s: the value looks like a secret; it is not shown. A secret never goes in git. Fix: put it in a file of root on the host, and write the path of that file here (a key like secret_file)", w.file, key))
}

func (w *walker) table(prefix string, t map[string]any) {
	for _, k := range slices.Sorted(maps.Keys(t)) {
		w.value(prefix+k, strings.ToLower(k), t[k])
	}
}

// value checks the value v of the key path at; name is its last part.
func (w *walker) value(at, name string, v any) {
	switch v := v.(type) {
	case map[string]any:
		w.table(at+".", v)
	case []map[string]any:
		for i, t := range v {
			w.table(fmt.Sprintf("%s %d, ", at, i+1), t)
		}
	case []any:
		prev := ""
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				w.value(at, name, x)
				prev = ""
				continue
			}
			w.item(at, name, prev, s)
			prev = s
		}
	case string:
		w.text(at, name, v)
	case bool:
	default: // a number, a date: password = 1234
		if secretName(name) {
			w.secret(at)
		}
	}
}

// item checks one text of a list: an argument of a command, or NAME=value
// of env.
func (w *walker) item(at, name, prev, s string) {
	if k, v, ok := strings.Cut(s, "="); ok && secretName(optionName(k)) && v != "" && !cleanPath(v) {
		w.secret(at)
		return
	}
	if strings.HasPrefix(prev, "-") && !strings.Contains(prev, "=") && secretName(optionName(prev)) && !strings.HasPrefix(s, "-") && !cleanPath(s) {
		w.secret(at) // --token VALUE
		return
	}
	w.text(at, name, s)
}

func (w *walker) text(at, name, s string) {
	if s == "" {
		return
	}
	switch {
	case name == "credential_id" || name == "public_key":
		return // a [[passkey]]: public
	case name == "deploy_key" || name == "known_hosts" || strings.HasSuffix(name, "_file"):
		if !cleanPath(s) {
			w.errs = append(w.errs, fmt.Errorf("%s: %s: it is not a clean absolute path; it is not shown, as it may be the secret itself. Fix: write the full path of the file, like /etc/pullgate/NAME", w.file, at))
			return
		}
		for _, d := range writable {
			if within(d, s) {
				w.errs = append(w.errs, fmt.Errorf("%s: %s: %q is below %s, where not only root can write. Fix: use a file of root, like /etc/pullgate/NAME", w.file, at, s, d))
			}
		}
		return
	case secretName(name) && !cleanPath(s):
		w.secret(at)
		return
	}
	if u, err := url.Parse(s); err == nil && u.User != nil {
		if _, has := u.User.Password(); has {
			w.secret(at)
			return
		}
	}
	for _, m := range opaqueRE.FindAllString(s, -1) {
		if upperRE.MatchString(m) && lowerRE.MatchString(m) && digitRE.MatchString(m) {
			w.secret(at)
			return
		}
	}
}

// secretName reports whether a key with this name holds a secret.
func secretName(n string) bool { return secretNameRE.MatchString(n) }

// optionName is --api-token or API_TOKEN as a key: api_token.
func optionName(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimLeft(s, "-")), "-", "_")
}

func cleanPath(s string) bool { return filepath.IsAbs(s) && filepath.Clean(s) == s }

// defined reports whether the TOML text b sets the top-level key k.
func defined(b []byte, k string) bool {
	var t map[string]any
	md, err := toml.Decode(string(b), &t)
	return err == nil && md.IsDefined(k)
}
