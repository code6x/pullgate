package faketg

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ReadHTML reads the text of a message as Telegram does with parse_mode =
// HTML, for the tags and the entities that pullgate uses. An error is a
// message that Telegram refuses or shows wrong: a tag that is not closed,
// one inside another, a "<", ">" or "&" that is not escaped, or a <code>
// that is longer than one line.
//
// shown is the text that the chat shows. loose is the part of it that stands
// outside of <code> and <pre>: there, Telegram makes links, mentions and
// commands.
func ReadHTML(text string) (shown, loose string, err error) {
	if !utf8.ValidString(text) {
		return "", "", errors.New("the text is not UTF-8")
	}
	var all, out strings.Builder
	open := "" // the tag that is open
	add := func(s string) {
		all.WriteString(s)
		if open != "code" && open != "pre" {
			out.WriteString(s)
		}
	}
	for text != "" {
		switch text[0] {
		case '<':
			tag, rest, ok := strings.Cut(text[1:], ">")
			switch {
			case ok && open == "" && (tag == "b" || tag == "code" || tag == "pre"):
				open = tag
			case ok && open != "" && tag == "/"+open:
				open = ""
			default:
				return "", "", fmt.Errorf("a wrong tag at %.40q, where the open tag is %q", text, open)
			}
			text = rest
		case '&':
			name, rest, _ := strings.Cut(text[1:], ";")
			c, ok := map[string]string{"lt": "<", "gt": ">", "amp": "&", "quot": `"`, "#34": `"`, "#39": "'"}[name]
			if !ok {
				return "", "", fmt.Errorf("a wrong entity at %.40q", text)
			}
			add(c)
			text = rest
		case '>':
			return "", "", fmt.Errorf("a > that is not escaped at %.40q", text)
		default:
			n := strings.IndexAny(text, "<>&")
			if n < 0 {
				n = len(text)
			}
			if open == "code" && strings.Contains(text[:n], "\n") {
				return "", "", fmt.Errorf("a line break in <code> at %.40q", text)
			}
			add(text[:n])
			text = text[n:]
		}
	}
	if open != "" {
		return "", "", fmt.Errorf("the tag <%s> is not closed", open)
	}
	return all.String(), out.String(), nil
}
