// Package passkey is the level "signed" of approval (DESIGN.md section
// 30, "Assurance levels"): the canonical records that an approver signs,
// the challenge, and root's checks of a WebAuthn assertion and of a
// registration. It uses only the Go standard library. It has no side
// effects except the sign counts (counts_linux.go).
package passkey

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/url"
	"time"
)

// Prefix starts the bytes of every challenge, so a signature for
// pullgate can never be one for anything else.
const Prefix = "pullgate-approval-v1\n"

// Kinds of a record.
const (
	KindCommit = "commit"
	KindUpdate = "update"
)

// CommitRecord is the canonical record of a question for a commit (and
// for a drift re-apply). The fields are in the order of DESIGN.md
// section 30; encoding/json keeps it.
type CommitRecord struct {
	Kind       string   `json:"kind"`
	QuestionID string   `json:"question_id"`
	Host       string   `json:"host"`
	Instance   string   `json:"instance"`
	RepoSHA256 string   `json:"repo_sha256"`
	SHA        string   `json:"sha"`
	OldSHA     string   `json:"old_sha"`
	Actions    []string `json:"actions"`
	TextSHA256 string   `json:"text_sha256"`
	Asked      string   `json:"asked"`
	Expires    string   `json:"expires"`
}

// UpdateRecord is the canonical record of a question for an update of
// pullgate itself (DESIGN.md section 15).
type UpdateRecord struct {
	Kind       string   `json:"kind"`
	QuestionID string   `json:"question_id"`
	Host       string   `json:"host"`
	Version    string   `json:"version"`
	FileSHA256 string   `json:"file_sha256"`
	Installed  string   `json:"installed"`
	Actions    []string `json:"actions"`
	TextSHA256 string   `json:"text_sha256"`
	Asked      string   `json:"asked"`
	Expires    string   `json:"expires"`
}

// Time is a time of a record: RFC 3339 in UTC with seconds.
func Time(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// Canonical is the bytes of a record: JSON with no spaces, as
// encoding/json writes it. A record with no actions is an error: it
// cannot be decided.
func Canonical(r any) ([]byte, error) {
	switch v := r.(type) {
	case CommitRecord:
		if v.Kind != KindCommit || len(v.Actions) == 0 {
			return nil, errors.New("a commit record needs the kind commit and its actions")
		}
	case UpdateRecord:
		if v.Kind != KindUpdate || len(v.Actions) == 0 {
			return nil, errors.New("an update record needs the kind update and its actions")
		}
	default:
		return nil, errors.New("not a record")
	}
	return json.Marshal(r)
}

// Challenge is SHA-256(Prefix + record + "\n" + action): one signature
// is good for one action of one record only.
func Challenge(record []byte, action string) []byte {
	h := sha256.New()
	h.Write([]byte(Prefix))
	h.Write(record)
	h.Write([]byte("\n" + action))
	return h.Sum(nil)
}

// SignLink is the link to the signing page for a record: the record and
// the text of the question go in the fragment (after #), which a browser
// does not send to the server. The page shows both, checks the text
// against text_sha256, and computes the challenge from the record.
// rp is the relying party ID, which the page passes to the passkey;
// root checks its hash in every signature.
func SignLink(page, rp string, record []byte, text string) string {
	return page + "#r=" + B64(record) + "&t=" + B64([]byte(text)) + "&rp=" + url.QueryEscape(rp)
}
