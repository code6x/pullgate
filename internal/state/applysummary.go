package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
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
	Version      int      `json:"version"` // 1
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
	return parseSummary(b)
}

// parseSummary is ParseSummary without the size limit, also for the
// record: there the JSON of the same summary can be longer.
func parseSummary(b []byte) (*Summary, error) {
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
	for _, c := range []struct {
		key string
		n   *int
	}{{"ok", f.OK}, {"changed", f.Changed}, {"failed", f.Failed}, {"skipped", f.Skipped}} {
		if c.n == nil {
			return nil, fmt.Errorf("the count %s is missing", c.key)
		}
	}
	s := &Summary{Version: f.Version, OK: *f.OK, Changed: *f.Changed, Failed: *f.Failed, Skipped: *f.Skipped, ChangedSteps: f.ChangedSteps, FailedSteps: f.FailedSteps}
	if err := s.Check(); err != nil {
		return nil, err
	}
	return s, nil
}

// Check checks the version, the counts and the names. A sink plugin calls
// it again before it posts them.
func (s *Summary) Check() error {
	if s.Version != 1 {
		return errors.New("its version is not 1")
	}
	for _, c := range []struct {
		key string
		n   int
	}{{"ok", s.OK}, {"changed", s.Changed}, {"failed", s.Failed}, {"skipped", s.Skipped}} {
		if c.n < 0 || c.n > maxSummaryCount {
			return fmt.Errorf("the count %s is not from 0 to %d", c.key, maxSummaryCount)
		}
	}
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
	x.Version, x.Summary.Version = 1, 1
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
	// The errors never hold text of the record: /status sends them.
	broken := func(why string) (*ApplySummary, error) {
		return nil, fmt.Errorf("the record %s is broken: %s. Fix: remove it; the next apply writes it again", d.ApplySummaryFile(), why)
	}
	var x struct {
		ApplySummary
		Summary json.RawMessage `json:"summary"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(&x) != nil {
		return broken("it is not a JSON record of this version of pullgate")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return broken("there is more after the record")
	}
	if x.Version != 1 || !shaRE.MatchString(x.SHA) {
		return broken("its version or its commit is wrong")
	}
	s, err := parseSummary(x.Summary)
	if err != nil {
		return broken(err.Error())
	}
	x.ApplySummary.Summary = *s
	return &x.ApplySummary, nil
}

// shaRE is the form of a full commit ID (SHA-1 or SHA-256).
var shaRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
