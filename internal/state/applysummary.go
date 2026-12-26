package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/code6x/pullgate/internal/message"
)

// The limits of the summary of an apply (DESIGN.md section 11).
const (
	// MaxSummaryFile is the largest file of PULLGATE_SUMMARY_FILE.
	MaxSummaryFile = 4 << 10
	// MaxSummarySteps is the most names in each of the two lists.
	MaxSummarySteps = 20
	// MaxSummaryName is the most characters of one name.
	MaxSummaryName = 100
	// maxSummaryCount is the largest count.
	maxSummaryCount = 1_000_000
	// maxSummaryRecord is the largest record that is read. JSON writes
	// "<" as 6 bytes, so a record can be 6 times its file.
	maxSummaryRecord = 8 * MaxSummaryFile
)

// Summary is the summary of one apply: counts and the names of steps,
// never a value, a diff or the text of an error. The recipe makes it;
// ParseSummary checks its form. pullgate cannot know whether a name holds
// a secret: that is the duty of the recipe.
type Summary struct {
	OK           int      `json:"ok"`
	Changed      int      `json:"changed"`
	Failed       int      `json:"failed"`
	Skipped      int      `json:"skipped"`
	ChangedSteps []string `json:"changed_steps,omitempty"`
	FailedSteps  []string `json:"failed_steps,omitempty"`
}

var summaryKeys = []string{"version", "ok", "changed", "failed", "skipped", "changed_steps", "failed_steps"}

var errSummaryForm = errors.New("it is not a JSON object with only the keys " + strings.Join(summaryKeys, ", "))

// Counts are the counts as text: "ok 5, changed 2, failed 0, skipped 1".
func (s *Summary) Counts() string {
	return fmt.Sprintf("ok %d, changed %d, failed %d, skipped %d", s.OK, s.Changed, s.Failed, s.Skipped)
}

// ParseSummary checks the bytes of PULLGATE_SUMMARY_FILE: one JSON object
// of version 1 with the four counts, no unknown key, and names that are
// short plain text of one line. Its errors never hold text of the file.
func ParseSummary(b []byte) (*Summary, error) {
	if len(b) > MaxSummaryFile {
		return nil, fmt.Errorf("it is larger than %d bytes", MaxSummaryFile)
	}
	// The keys must be exact: encoding/json also takes "OK" for "ok".
	var keys map[string]json.RawMessage
	if json.Unmarshal(b, &keys) == nil {
		for k := range keys {
			if !slices.Contains(summaryKeys, k) {
				return nil, errSummaryForm
			}
		}
	}
	var f struct {
		Version      int      `json:"version"`
		OK           *int     `json:"ok"`
		Changed      *int     `json:"changed"`
		Failed       *int     `json:"failed"`
		Skipped      *int     `json:"skipped"`
		ChangedSteps []string `json:"changed_steps"`
		FailedSteps  []string `json:"failed_steps"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(&f) != nil {
		// Not the error of the decoder: it can quote the file.
		return nil, errSummaryForm
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is more after the JSON object")
	}
	if f.Version != 1 {
		return nil, errors.New("its version is not 1")
	}
	for _, c := range []struct {
		key string
		n   *int
	}{{"ok", f.OK}, {"changed", f.Changed}, {"failed", f.Failed}, {"skipped", f.Skipped}} {
		if c.n == nil || *c.n < 0 || *c.n > maxSummaryCount {
			return nil, fmt.Errorf("the count %s is missing or not from 0 to %d", c.key, maxSummaryCount)
		}
	}
	s := &Summary{OK: *f.OK, Changed: *f.Changed, Failed: *f.Failed, Skipped: *f.Skipped, ChangedSteps: f.ChangedSteps, FailedSteps: f.FailedSteps}
	return s, s.checkSteps()
}

func (s *Summary) checkSteps() error {
	for _, l := range []struct {
		key   string
		names []string
		count int
	}{{"changed_steps", s.ChangedSteps, s.Changed}, {"failed_steps", s.FailedSteps, s.Failed}} {
		if len(l.names) > MaxSummarySteps {
			return fmt.Errorf("%s has more than %d names", l.key, MaxSummarySteps)
		}
		if len(l.names) > 0 && l.count == 0 {
			return fmt.Errorf("%s has names, but its count is 0", l.key)
		}
		for i, n := range l.names {
			// Clean changes each control and invisible character, a
			// newline too, so a name that it keeps is one plain line.
			if strings.TrimSpace(n) == "" || utf8.RuneCountInString(n) > MaxSummaryName || message.Clean(n) != n {
				return fmt.Errorf("name %d of %s is empty, longer than %d characters, or not plain text of one line", i+1, l.key, MaxSummaryName)
			}
		}
	}
	return nil
}

// ApplySummary is the record of the summary of the last apply. It is its
// own file, apply-summary.json, as Decision is.
type ApplySummary struct {
	Version int    `json:"version"`
	SHA     string `json:"sha"` // the commit of the apply
	// Deployment is the apply that wrote it (InProgress.Deployment): the
	// summary counts only for that one, also after a reboot.
	Deployment string    `json:"deployment"`
	At         time.Time `json:"at"`
	Summary    Summary   `json:"summary"`
}

// ApplySummaryFile is the record of the summary of the last apply.
func (d Dir) ApplySummaryFile() string { return d.file("apply-summary.json") }

// SaveApplySummary writes the record atomically (root, 0600).
func (d Dir) SaveApplySummary(x ApplySummary) error {
	x.Version = 1
	b, err := json.Marshal(x)
	if err != nil {
		return err
	}
	return WriteFileAtomic(d.ApplySummaryFile(), append(b, '\n'), 0o600)
}

// DropApplySummary removes the record: a new apply starts.
func (d Dir) DropApplySummary() error { return removeFile(d.ApplySummaryFile()) }

// LastApplySummary reads the record: nil when the last apply gave no good
// summary.
func (d Dir) LastApplySummary() (*ApplySummary, error) {
	b, err := readPrivateFile(d.ApplySummaryFile(), maxSummaryRecord)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the summary of the last apply: %w", err)
	}
	x := &ApplySummary{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(x); err != nil {
		return nil, fmt.Errorf("the record %s is broken: %w. Fix: remove it; the next apply writes it again", d.ApplySummaryFile(), err)
	}
	if x.Version != 1 {
		return nil, fmt.Errorf("the record %s has version %d, not 1. Fix: remove it; the next apply writes it again", d.ApplySummaryFile(), x.Version)
	}
	if err := x.Summary.checkSteps(); err != nil {
		return nil, fmt.Errorf("the record %s is broken: %w. Fix: remove it; the next apply writes it again", d.ApplySummaryFile(), err)
	}
	return x, nil
}
