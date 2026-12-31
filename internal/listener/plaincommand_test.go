package listener

import (
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// plainCommand is a command that acts, as Telegram would make it a link:
// at the start of the text or after a space or punctuation, but not in a
// path or a tag.
var plainCommand = regexp.MustCompile(`(^|[^\w/<>.-])/(check|pause|resume|ask_again|reboot|update|add)($|[^a-zA-Z0-9_/-])`)

// inCode is the text that Telegram does not make a link of.
var inCode = regexp.MustCompile(`(?s)<code>.*?</code>|<pre>.*?</pre>`)

// notInHTML are texts that Telegram does not get as they are.
var notInHTML = []string{
	// Why root or the listener refuses: for the log.
	"is a request of /add", "is a request of /reboot", "is a request of the updates", "not /check or /check NAME",
	// The answer to a tap: plain text, with no links.
	"/reboot is not supported here", "Send /reboot.",
	"/update is not supported here", "This button does not work any more. Send /update.", "The request was not saved. Send /update: ",
	// Shown to the chat only in <code> (message.Reason and the like).
	"the /add message", "changes right now. Fix: send /add again", "another /add with fields came", "the command and the notice of /reboot",
}

// TestNoPlainCommandInMessages: a command in a message is a link, and one
// tap on an old message sends it (code6x/pullgate#296). So a text of
// pullgate names a command only in <code>. It reads the string literals of
// internal/, with "x" for each part that is not one. Left out: logs, errors
// and the terminal, which Telegram does not read as they are, and the menu.
func TestNoPlainCommandInMessages(t *testing.T) {
	// Packages that write only to a terminal or to an error.
	terminal := []string{"bootstrap", "config", "doctor", "enroll", "ghkeep"}
	notSent := []string{"Debug", "Info", "Warn", "Error", "Errorf", "New", "Fprintf", "Fprintln", "errf"}
	fset := gotoken.NewFileSet()
	var text func(e ast.Expr) string
	text = func(e ast.Expr) string {
		switch v := e.(type) {
		case *ast.BasicLit:
			if s, err := strconv.Unquote(v.Value); err == nil && v.Kind == gotoken.STRING {
				return s
			}
		case *ast.BinaryExpr:
			return text(v.X) + text(v.Y)
		}
		return "x"
	}
	root := filepath.Join("..")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && slices.Contains(terminal, d.Name()) {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		var visit func(n ast.Node) bool
		visit = func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.CallExpr:
				if s, ok := v.Fun.(*ast.SelectorExpr); ok && slices.Contains(notSent, s.Sel.Name) {
					return false
				}
			case *ast.KeyValueExpr:
				if k, ok := v.Key.(*ast.Ident); ok && k.Name == "Menu" {
					return false
				}
			case *ast.ValueSpec:
				// /help and doctor name what Windows and macOS lack: none
				// of those commands acts there.
				if v.Names[0].Name == "WindowsMissing" || v.Names[0].Name == "MacOSMissing" {
					return false
				}
			case *ast.BinaryExpr, *ast.BasicLit:
				s := inCode.ReplaceAllString(text(v.(ast.Expr)), "x")
				// A literal that is only the command is compared, not sent.
				if strings.ContainsAny(strings.TrimSpace(s), " ") && plainCommand.MatchString(s) && !slices.ContainsFunc(notInHTML, func(k string) bool { return strings.Contains(s, k) }) {
					t.Errorf("%s: a command outside <code>: %q", fset.Position(v.Pos()), s)
				}
				// The calls inside a chain have texts of their own.
				ast.Inspect(v, func(c ast.Node) bool {
					call, ok := c.(*ast.CallExpr)
					if ok {
						ast.Inspect(call, visit)
					}
					return !ok
				})
				return false
			}
			return true
		}
		ast.Inspect(f, visit)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
