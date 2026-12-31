package config

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// NotASecretPath is the problem of a key that names the file of a secret and
// holds something else. It never has the value: an owner may paste the
// secret itself there, and the error goes to the journal.
const NotASecretPath = "it is not a clean absolute path (the secret itself here is a mistake: it goes into the file)" //nolint:gosec // a text, no secret

// valueRE finds the quoted parts and the long numbers of a text of the TOML
// decoder. One character ('=') and the name of a key are no value of a file:
// they stay.
var valueRE = regexp.MustCompile(`Key '[^']*'|'(?:[^'\\]|\\.[0-9a-fA-F]*)'|'[^']*'|"(?:[^"\\]|\\.)*"|[0-9+-][0-9a-zA-Z_.+-]{9,}|\S+ is out of `)

// lastKeyRE is a key as pullgate writes it. No part of one is that long, but
// a line of a token can be.
var lastKeyRE = regexp.MustCompile(`^(?:[a-z0-9_]{1,30}(?:\.[a-z0-9_]{1,30})*)?$`)

// TOMLError is err of the TOML decoder with no value of the file in it: a
// secret that lost its quotes would go to the journal. The line, and mostly the
// key, stay.
func TOMLError(err error) error {
	var pe toml.ParseError
	if !errors.As(err, &pe) {
		return err
	}
	if !lastKeyRE.MatchString(pe.LastKey) {
		pe.LastKey = "" // a line of a pasted key can look like one: QQ==
	}
	pe.Message = valueRE.ReplaceAllStringFunc(pe.Message, func(q string) string {
		one := q[0] == '\'' && (utf8.RuneCountInString(q) == 3 || q[1] == '\\')
		if one || strings.HasPrefix(q, "Key ") || strings.Trim(q, `'"`) == "" {
			return q
		}
		if strings.HasSuffix(q, " is out of ") {
			return "(a value, not shown) is out of "
		}
		return "(a value, not shown)"
	})
	return errors.New(pe.Error())
}
