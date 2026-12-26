package hostfolder

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// secretForms are the forms of well-known secrets. They are looked for in
// the whole text of a file: a secret in a comment is in git too.
var secretForms = []struct {
	name string
	re   *regexp.Regexp
}{
	{"a Telegram bot token", regexp.MustCompile(`(?:^|[^0-9])[0-9]{6,20}:[A-Za-z0-9_-]{30,}`)},
	{"a GitHub token", regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)},
	{"a GitLab token", regexp.MustCompile(`\bgl(?:pat|dt|rt|cbt|ptt|ft|soat|imt|agent|oas)-[A-Za-z0-9_-]{20,}`)},
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY|AGE-SECRET-KEY-`)},
	{"a Slack token", regexp.MustCompile(`\bxox[a-z]-[A-Za-z0-9-]{10,}|\bxapp-[A-Za-z0-9-]{10,}`)},
	{"an AWS key", regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)},
	{"an API key", regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`)},
	{"a webhook URL", regexp.MustCompile(`(?i)hooks\.slack\.com/services/|discord(?:app)?\.com/api/webhooks/`)},
	{"a heartbeat URL", regexp.MustCompile(`(?i)\bhc-ping\.com/[0-9a-z]`)},
	{"an Authorization header", regexp.MustCompile(`(?i)\bauthorization:\s*(?:bearer|basic|token)\s+[^\s"'<$]{6,}`)},
	{"a URL with a password", regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/"'@:]*:[^\s/"'@]+@`)},
	{"a URL with a token", regexp.MustCompile(`(?i)\bhttps?://[^\s/"'@]+@`)},
}

var (
	// secretNameRE is a key that holds a secret, by its name.
	secretNameRE = regexp.MustCompile(`(?:^|_)(?:token|secret|password|passwd|passphrase|pass|pwd|auth|credentials?|authorization|bearer|(?:api|private|secret|access|signing|encryption|auth)_?key)$`)
	// passwordRE is one whose value may be a number.
	passwordRE = regexp.MustCompile(`(?:^|_)(?:password|passwd|passphrase|pass|pwd|secret)$`)
	// notSecretRE are values of such a key that are no secret.
	notSecretRE = regexp.MustCompile(`^(?:none|off|on|ok|yes|no|true|false|auto|env|file|stdin|default|basic|bearer|digest|oauth2|[0-9]{0,3})$`)
	// scpPasswordRE is user:password@host:path, the scp form of a git url.
	scpPasswordRE = regexp.MustCompile(`^[^/\s@:]+:[^\s@]+@[^\s@:/]+:[^\s]*$`)
	// digestRE is the end of a pinned container image.
	digestRE = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	runRE    = regexp.MustCompile(`[A-Za-z0-9]{20,}`)
	// looseRE is what may be a part of a secret, with a digit. Such a value is not
	// refused, but no error shows it.
	looseRE    = regexp.MustCompile(`[A-Za-z0-9+/=_-]{20,}`)
	hexRE      = regexp.MustCompile(`^[0-9a-fA-F]{20,}$`)
	nameRE     = regexp.MustCompile(`^[a-z0-9]{1,16}(?:[-_.][a-z0-9]{1,16})+$`)
	plainKeyRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// The limits of nesting in a TOML file. The TOML decoder needs memory with
// the square of the parts of a key, so a small file could use it all up.
const (
	maxKeyParts = 16
	maxNesting  = 8
)

// tooDeep is the line where a key has too many parts, or where tables and
// lists are nested too deep; 0 when there is none. It skips texts and
// comments as the decoder does.
func tooDeep(b []byte) int {
	line, dots, depth := 1, 0, 0
	for i := 0; i < len(b); i++ {
		switch c := b[i]; c {
		case '\n':
			line++
			dots = 0
		case '#':
			for i+1 < len(b) && b[i+1] != '\n' {
				i++
			}
		case '"', '\'':
			end := string(c)
			if long := strings.Repeat(end, 3); strings.HasPrefix(string(b[i:min(i+3, len(b))]), long) {
				end = long
			}
			for i += len(end); i < len(b) && !strings.HasPrefix(string(b[i:min(i+3, len(b))]), end); i++ {
				if b[i] == '\n' {
					if len(end) == 1 {
						i-- // not good TOML: the decoder stops here
						break
					}
					line++
				}
				if b[i] == '\\' && c == '"' {
					i++
				}
			}
			i += len(end) - 1
			// A long text may end with up to two quotes of its own.
			for n := 0; len(end) == 3 && n < 2 && i+1 < len(b) && b[i+1] == c; n++ {
				i++
			}
		case '.':
			if dots++; dots >= maxKeyParts {
				return line
			}
		case '[', '{':
			dots = 0
			if depth++; depth > maxNesting {
				return line
			}
		case ']', '}':
			dots = 0
			depth = max(0, depth-1)
		case '=', ',':
			dots = 0
		}
	}
	return 0
}

// random reports whether s holds a long text that looks random: 20 letters
// and digits in a row with upper case, lower case and digits, where the
// kind changes at least at every third character. A name like
// Example-Company-2026 or ExampleCompanyProduction2026 does not.
func random(s string) bool {
	kind := func(c byte) int {
		switch {
		case c >= '0' && c <= '9':
			return 1
		case c >= 'a' && c <= 'z':
			return 2
		}
		return 4
	}
	for _, m := range runRE.FindAllString(s, -1) {
		changes, kinds := 0, kind(m[0])
		for i := 1; i < len(m); i++ {
			kinds |= kind(m[i])
			if kind(m[i]) != kind(m[i-1]) {
				changes++
			}
		}
		if kinds == 7 && changes*3 >= len(m) {
			return true
		}
	}
	return false
}

// writable are folders where other users can write or that do not outlive
// a boot: no file of root belongs there.
var writable = []string{"/tmp", "/var/tmp", "/dev", "/proc", "/sys", "/home", "/run/user"}

// secrets finds what must not be in git, and paths of secrets that are
// not a good path of root. The errors name the key, never the value.
// hide are the values that are taken but that no error may show.
func secrets(file string, b []byte, o Options) (errs []error, hide []string) {
	for _, f := range secretForms {
		if loc := f.re.FindIndex(b); loc != nil {
			line := 1 + strings.Count(string(b[:loc[0]]), "\n")
			return []error{fmt.Errorf("%s: line %d looks like %s; it is not shown. A secret never goes in git: everybody who can read the repo has it now. Fix: make a new secret, put it in a file of root on the host, and write only the path of that file here", file, line, f.name)}, nil
		}
	}
	if !strings.HasSuffix(file, ".toml") {
		return nil, nil
	}
	if line := tooDeep(b); line > 0 {
		return []error{fmt.Errorf("%s: line %d has a key of too many parts, or tables and lists nested too deep. Fix: correct it", file, line)}, nil
	}
	var t map[string]any
	if _, err := toml.Decode(string(b), &t); err != nil {
		// Not the text of the error: it may show a value.
		var pe toml.ParseError
		if errors.As(err, &pe) {
			return []error{fmt.Errorf("%s: line %d is not good TOML. Fix: correct it (a text needs quotes)", file, pe.Position.Line)}, nil
		}
		return []error{fmt.Errorf("%s: it is not good TOML. Fix: correct it", file)}, nil
	}
	w := &walker{file: file, test: o.Test}
	w.table("", t)
	return w.errs, w.hide
}

// redact is err with each of the values in hide left out of its text.
func redact(err error, hide []string) error {
	t := err.Error()
	for _, v := range hide {
		for _, form := range []string{strconv.Quote(v), v, strings.Trim(strconv.Quote(v), `"`)} {
			t = strings.ReplaceAll(t, form, "(not shown)")
		}
	}
	if t == err.Error() {
		return err
	}
	return errors.New(t)
}

// walker looks at each value of a TOML file.
type walker struct {
	file string
	errs []error
	hide []string
	test bool // paths below /tmp are fine
}

func (w *walker) secret(key string) {
	w.errs = append(w.errs, fmt.Errorf("%s: %s: the value looks like a secret; it is not shown. A secret never goes in git. Fix: put it in a file of root on the host, and write the path of that file here (a key like secret_file). If it is no secret, write it in another way: under another key, or in a file that the command reads", w.file, key))
}

func (w *walker) table(prefix string, t map[string]any) {
	for _, k := range slices.Sorted(maps.Keys(t)) {
		if knownSecret(k) || random(k) {
			w.secret(prefix + "(a key that is not shown)")
			continue
		}
		shown := k
		if loose(k) {
			w.hide = append(w.hide, k)
			shown = "(a key that is not shown)"
		} else if !plainKeyRE.MatchString(k) {
			shown = "(a key with other characters than A-Z a-z 0-9 _ -)"
		}
		w.value(prefix+shown, strings.ToLower(k), t[k])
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
		argv := make([]string, len(v)) // "" is no text
		for i, x := range v {
			argv[i], _ = x.(string)
		}
		for i, x := range v {
			if _, ok := x.(string); ok {
				w.item(at, name, argv, i)
			} else {
				w.value(at, name, x)
			}
		}
	case string:
		w.text(at, name, v)
	case bool:
	default: // a number, a date: password = 1234
		if passwordRE.MatchString(name) {
			w.secret(at)
		}
	}
}

// item checks the text i of a list: an argument of a command, or
// NAME=value of env.
func (w *walker) item(at, name string, argv []string, i int) {
	s, prev := argv[i], ""
	if i > 0 {
		prev = argv[i-1]
	}
	if knownSecret(s) || scriptSecret(s) {
		w.secret(at)
		return
	}
	if isScript(argv, i) {
		// Its words are checked. As a whole it is no NAME=value and no URL.
		if random(s) {
			w.secret(at)
			return
		}
		w.hideValue(s)
		return
	}
	if k, v, ok := strings.Cut(s, "="); ok {
		if isSecret(optionName(k), v) || urlSecret(v) {
			w.secret(at)
			return
		}
		if !strings.Contains(k, "://") && strings.Contains(v, "://") {
			w.hideValue(s)
			s = v // the text is no URL, its value is
		}
	}
	if strings.HasPrefix(prev, "-") && !strings.Contains(prev, "=") && !strings.HasPrefix(s, "-") && isSecret(optionName(prev), s) {
		w.secret(at) // --token VALUE
		return
	}
	w.text(at, name, s)
}

var (
	shellRE       = regexp.MustCompile(`^(?:ba|da|a|k|mk|z)?sh$`)
	shellOptionRE = regexp.MustCompile(`^-[a-z]*c$`)
)

// isScript reports whether the argument i is the script of a shell: the
// one after "sh -c".
func isScript(argv []string, i int) bool {
	return i >= 2 && shellOptionRE.MatchString(argv[i-1]) &&
		slices.ContainsFunc(argv[:i-1], func(a string) bool { return shellRE.MatchString(filepath.Base(a)) })
}

// scriptEnds are the characters that end a word of a shell script.
const scriptEnds = " \t\r\n;&|()<>'\"`"

// maxQuoted is how much of a value in quotes is looked at. The end of a
// longer one is not needed: it is no plain $NAME.
const maxQuoted = 1024

// scriptSecret looks at each word of a script, a URL, or
// --env=NAME=value: the ones with NAME=value, also when the value is in
// quotes.
func scriptSecret(s string) bool {
	var open []byte // the quotes and the ( that did not end yet
	top := func() byte {
		if len(open) == 0 {
			return 0
		}
		return open[len(open)-1]
	}
	for start, i := 0, 0; i <= len(s); i++ {
		if i < len(s) && !strings.ContainsRune(scriptEnds, rune(s[i])) {
			continue
		}
		word := s[start:i]
		start = i + 1
		if wordSecret(word) {
			return true
		}
		if i == len(s) {
			break
		}
		c := s[i]
		if (c == '"' || c == '\'') && c != top() { // it starts a value
			name, ok := strings.CutSuffix(strings.TrimSuffix(word, "$"), "=")
			v := quoted(s[i:min(i+maxQuoted, len(s))])
			if c == '\'' && top() != '"' { // here a $ is only a character
				ok = ok && isSecret(optionName(lastKey(name)), v)
			} else {
				ok = ok && secretValue(lastKey(name), v)
			}
			if ok {
				return true
			}
		}
		escaped := i > 0 && s[i-1] == '\\' && top() != '\''
		switch {
		case escaped:
		case (c == '"' || c == '\'') && c == top(), c == ')' && top() == '(':
			open = open[:len(open)-1]
		case c == '(' && (top() == 0 || top() == '(' || (top() == '"' && strings.HasSuffix(word, "$"))),
			(c == '"' || c == '\'') && (top() == 0 || top() == '('):
			open = append(open, c)
		}
	}
	return false
}

// quoted is the text in the quotes at the start of s; all of s when they
// do not end. In double quotes, a $(command) may have quotes of its own.
func quoted(s string) string {
	depth := 0
	for i := 1; i < len(s); i++ {
		switch {
		case s[0] == '"' && s[i] == '\\':
			i++
		case s[0] == '"' && (strings.HasPrefix(s[i:], "$(") || (depth > 0 && s[i] == '(')):
			depth++
			if s[i] == '$' {
				i++
			}
		case depth > 0 && s[i] == ')':
			depth--
		case depth == 0 && s[i] == s[0]:
			return s[1:i]
		}
	}
	return s[1:]
}

var (
	varNameRE = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*|[0-9@*])`)
	// inBracesRE is NAME in ${NAME:-default}, with what comes before the
	// default. The other forms, like ${NAME#cut}, have none.
	inBracesRE = regexp.MustCompile(`^[A-Za-z0-9_]+:?[-+=]`)
	// plainRestRE is what may stand beside a variable: signs, the words of a
	// header, or a path like $DIR/token.
	plainRestRE = regexp.MustCompile(`(?i)^(?:[\s:/.,@_+-]*|\s*(?:authorization:)?\s*(?:(?:bearer|basic|token)\b)?[\s:]*|(?:/[a-z0-9_.-]{1,32})+)$`)
)

// written is the part of a value that is written in the script itself. The
// parts that a shell reads from another place are left out: $NAME, $1,
// ${NAME}, $(command), `command`, and the $ at the end of a word before a
// (command). A default, as in ${NAME:-default}, is written in the script.
func written(v string) string {
	var out strings.Builder
	for i := 0; i < len(v); {
		rest := v[i+1:]
		switch {
		case v[i] == '`' && strings.Contains(rest, "`"):
			i += strings.Index(rest, "`") + 2
		case v[i] != '$':
			out.WriteByte(v[i])
			i++
		case rest == "":
			i++
		case rest[0] == '(' || rest[0] == '{':
			end, closing := len(rest), byte(')')
			if rest[0] == '{' {
				closing = '}'
			}
			for n, depth := 0, 0; n < len(rest); n++ {
				if rest[n] == rest[0] {
					depth++
				} else if rest[n] == closing {
					depth--
				}
				if depth == 0 {
					end = n
					break
				}
			}
			if in := rest[1:end]; rest[0] == '{' {
				out.WriteString(written(defaultOf(in)))
			}
			i += 1 + min(end+1, len(rest))
		default:
			n := varNameRE.FindString(rest)
			if n == "" {
				out.WriteByte('$')
			}
			i += 1 + len(n)
		}
	}
	return out.String()
}

// defaultOf is the default in the braces of ${NAME:-default}.
func defaultOf(in string) string {
	if m := inBracesRE.FindString(in); m != "" {
		return in[len(m):]
	}
	return ""
}

// secretValue reports whether NAME=v in a script holds a secret. It does
// not when v is only read from another place, like $TOKEN or
// "Bearer $TOKEN".
func secretValue(name, v string) bool {
	if !isSecret(optionName(name), v) {
		return false
	}
	w := written(v[:min(len(v), maxQuoted)])
	return w == v || random(w) || (!plainRestRE.MatchString(w) && !notSecretRE.MatchString(strings.ToLower(strings.TrimSpace(w))))
}

// lastKey is the key at the end of a text before a =, like token of
// https://h/x?a=1&token, or of --env=token. A / ends it only in a URL.
func lastKey(s string) string {
	ends := "=?&:,{"
	if strings.Contains(s, "://") {
		ends += "/"
	}
	return s[strings.LastIndexAny(s, ends)+1:]
}

// wordSecret reports whether a word holds NAME=value with a secret, also
// after another = or in the query of a URL.
func wordSecret(word string) bool {
	u := word // the URL of NAME=URL
	scheme := strings.Index(word, "://")
	if scheme >= 0 {
		u = u[strings.LastIndex(u[:scheme], "=")+1:]
	}
	if urlHasSecret(u, secretValue) {
		return true
	}
	query := strings.Index(word, "?")
	for at, i := 0, 0; i < len(word); i++ { // at is where the key starts
		if word[i] != '=' {
			continue
		}
		k, v := word[at:i], word[i+1:]
		if scheme >= 0 && scheme < i {
			k = k[strings.LastIndex(k, "/")+1:]
		}
		if query >= 0 && query < i {
			v, _, _ = strings.Cut(v, "&") // the next one is looked at alone
		}
		if secretValue(lastKey(k), v) {
			return true
		}
		at = i + 1
	}
	return false
}

func (w *walker) text(at, name, s string) {
	// The settings of a plugin are its own: there, a key like
	// template_file may hold another thing than a path.
	settings := strings.Contains(at, "settings.")
	switch {
	case knownSecret(s): // here the escapes of TOML are resolved
		w.secret(at)
		return
	case s == "" || name == "credential_id" || name == "public_key": // a [[passkey]]: public
		return
	case name == "deploy_key" || name == "known_hosts" || (strings.HasSuffix(name, "_file") && !settings):
		if !cleanPath(s) || random(s) {
			w.errs = append(w.errs, fmt.Errorf("%s: %s: it is not a clean absolute path; it is not shown, as it may be the secret itself. Fix: write the full path of the file, like /etc/pullgate/NAME", w.file, at))
			return
		}
		for _, d := range writable {
			if within(d, s) && !w.test {
				w.errs = append(w.errs, fmt.Errorf("%s: %s: the path is below %s, where not only root can write. Fix: use a file of root, like /etc/pullgate/NAME", w.file, at, d))
			}
		}
	case isSecret(name, s) || urlSecret(s) || (random(s) && !strings.HasPrefix(s, "ssh-")):
		w.secret(at)
		return
	}
	w.hideValue(s)
}

// hideValue keeps s, and its parts, out of the errors when it may hold a
// secret.
func (w *walker) hideValue(s string) {
	if strings.Contains(s, "://") || (!cleanPath(s) && loose(s)) {
		w.hide = append(w.hide, s)
	}
	if !cleanPath(s) {
		// An error may show only a part, like the OWNER of a URL.
		for _, p := range strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune("/?&:@ ", r) }) {
			if loose(p) {
				w.hide = append(w.hide, p)
			}
		}
	}
}

// knownSecret reports whether s holds the form of a well-known secret.
func knownSecret(s string) bool {
	for _, f := range secretForms {
		if f.re.MatchString(s) {
			return true
		}
	}
	return false
}

// loose reports whether s may hold a part of a secret. A name of words with
// a - between them, like example-production-web-01, is no such text.
func loose(s string) bool {
	if !looseRE.MatchString(s) {
		return false
	}
	if hexRE.MatchString(strings.ReplaceAll(s, "-", "")) { // also a UUID
		return true
	}
	return strings.ContainsAny(s, "0123456789") && !nameRE.MatchString(s)
}

// urlSecret reports whether s is a URL, or USER:PASSWORD@HOST, with a
// password or a secret in its query.
func urlSecret(s string) bool {
	return urlHasSecret(s, func(k, v string) bool { return isSecret(optionName(k), v) })
}

// urlHasSecret is urlSecret; secret says it for one key of the query.
func urlHasSecret(s string, secret func(k, v string) bool) bool {
	_, rest, ok := strings.Cut(s, "://")
	if !ok {
		return scpPasswordRE.MatchString(s) && !digestRE.MatchString(s)
	}
	u, err := url.Parse(s)
	if err != nil {
		return strings.Contains(rest, "@") // it may hold a password with a /
	}
	if _, has := u.User.Password(); has {
		return true
	}
	for k, vs := range u.Query() {
		for _, v := range vs {
			if secret(k, v) {
				return true
			}
		}
	}
	return false
}

// isSecret reports whether a key with this name holds a secret, and v is
// one: not empty, not a path, and not a word like "none".
func isSecret(name, v string) bool {
	return secretNameRE.MatchString(name) && !strings.HasPrefix(name, "no_") && !strings.HasPrefix(name, "ask_") &&
		!cleanPath(v) && !notSecretRE.MatchString(v)
}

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
