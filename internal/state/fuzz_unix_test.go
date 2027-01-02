//go:build unix

package state

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
)

// FuzzStateFiles: the drift record, the record of the last apply and the
// pause file. root takes a record only from a private regular file with one
// JSON value in it, and /resume lifts only a pause that /pause wrote.
func FuzzStateFiles(f *testing.F) {
	sha := strings.Repeat("a", 40)
	drift := `{"version":1,"run_at":"2026-11-11T12:00:00Z","applied":"` + sha + `","result":"drift","exit":1,"text":"a <b>\nc"}`
	for i, s := range append([]string{
		drift, drift + "\n", drift + "{}", drift + "]", strings.Replace(drift, "1", "2", 1), strings.Replace(drift, "exit", "Exit", 1), strings.Replace(drift, "exit", "other", 1),
		drift + strings.Repeat(" ", maxDrift),
		`{"version":1,"sha":"` + sha + `","deployment":"x","at":"2026-11-11T12:00:00Z","summary":` + fuzzSummaries[1] + `}`,
		`{"version":1,"sha":"../x","deployment":"x","at":"2026-11-11T12:00:00Z","summary":` + fuzzSummaries[0] + `}`,
		`{"version":1,"sha":"` + sha + `","deployment":"x","at":"2026-11-11T12:00:00Z","summary":` + fuzzSummaries[15] + `}`,
		ChannelPause + "2026-11-11 12:00 UTC\n", TelegramPause + "2026-11-11 12:00 UTC\n", ChannelPause + "2026-11-11 12:00 UTC", ChannelPause + "2026-11-11 12:00 UTC\n\n",
		ChannelPause + "2026-11-11 12:00 UTC\nby root\n", "by root: " + ChannelPause + "2026-11-11 12:00 UTC\n", "a failed rollback\n", ChannelPause + "now\n", "\x00", strings.Repeat("x", 300),
	}, fuzzSummaries...) {
		f.Add([]byte(s), uint16(0o600), false)
		if i%3 == 0 {
			f.Add([]byte(s), uint16(0o600), true)
			f.Add([]byte(s), uint16(0o644), false)
		}
	}
	// As the two reasons of /pause are in DESIGN.md section 9: one line, and
	// nothing but the time after them.
	pauseRE := regexp.MustCompile(`\Apaused from (the channel|Telegram) at \d{4}-\d\d-\d\d \d\d:\d\d UTC\n\z`)
	f.Fuzz(func(t *testing.T, b []byte, mode uint16, link bool) {
		perm := os.FileMode(mode&0o777 | 0o600) // the owner can read it
		d := Dir{Path: filepath.Join(testgit.PrivateDir(t), "x")}
		if err := d.Ensure(); err != nil {
			t.Fatal(err)
		}
		// put writes the file; with link, it is a symlink to one outside of
		// the state directory.
		put := func(p string) {
			t.Helper()
			to := p
			if link {
				to = filepath.Join(filepath.Dir(d.Path), filepath.Base(p))
				if err := os.Symlink(to, p); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(to, b, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(to, perm); err != nil {
				t.Fatal(err)
			}
		}
		good := func(what string) {
			t.Helper()
			if link || perm&0o077 != 0 || len(b) > 64<<10 || !json.Valid(b) {
				t.Errorf("the %s was taken from a file with a link: %v, mode %o, %d bytes, one JSON value: %v", what, link, perm, len(b), json.Valid(b))
			}
		}

		put(d.DriftFile())
		if r, err := d.LoadDrift(); err == nil {
			good("drift record")
			if r.Version != 1 {
				t.Errorf("a drift record of version %d was taken", r.Version)
			}
			// JSON writes a "<" as 6 characters, so a text that root never
			// writes can be too large when it is written again.
			if err := d.SaveDrift(r); err != nil {
				t.Fatalf("a drift record that was taken cannot be written again: %v", err)
			}
			if fi, err := os.Lstat(d.DriftFile()); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
				t.Fatalf("the drift record is not a private file: %v %v", fi, err)
			} else if fi.Size() <= maxDrift {
				again, err := d.LoadDrift()
				if err != nil {
					t.Fatalf("a drift record that was written again is refused: %v", err)
				}
				x, _ := json.Marshal(r)
				if y, _ := json.Marshal(again); !bytes.Equal(x, y) {
					t.Errorf("the drift record is another one: %s, %s", x, y)
				}
			}
		}

		put(d.ApplySummaryFile())
		if r, err := d.LastApplySummary(); err == nil {
			good("record of the last apply")
			checkSummary(t, &r.Summary)
			if strings.Trim(r.SHA, "0123456789abcdef") != "" || (len(r.SHA) != 40 && len(r.SHA) != 64) {
				t.Errorf("the commit of the record is %q", r.SHA)
			}
			if err := d.SaveApplySummary(*r); err != nil {
				t.Fatal(err)
			}
			if again, err := d.LastApplySummary(); err != nil || again.Summary.Counts() != r.Summary.Counts() || again.SHA != r.SHA {
				t.Errorf("the record that was written again: %+v, %v", again, err)
			}
		} else if strings.Contains(err.Error(), fuzzMarker) {
			t.Errorf("the error shows text of the record: %v", err)
		}

		put(d.PauseFile())
		if !d.Paused() {
			t.Fatal("there is a pause file, but it is no pause")
		}
		if s := d.PauseReason(); len(s) > 200 || strings.Contains(s, "\n") || (link && s != "") {
			t.Errorf("the reason of the pause is %q", s)
		}
		uid := uint32(os.Geteuid())
		if d.ChannelPaused(uid + 1) {
			t.Error("the pause of another user counts as one of /pause")
		}
		channel := !link && pauseRE.Match(b)
		if got := d.ChannelPaused(uid); got != channel {
			t.Errorf("the pause %q is one of /pause: %v, want %v", b, got, channel)
		}
		lifted, err := d.ResumeChannel(uid)
		if err != nil || lifted != channel || d.Paused() == lifted {
			t.Errorf("/resume lifted the pause %q: %v (%v), want %v", b, lifted, err, channel)
		}
		if !lifted {
			if now, err := os.ReadFile(d.PauseFile()); err != nil || !bytes.Equal(now, b) {
				t.Errorf("/resume changed the pause %q to %q (%v)", b, now, err)
			}
		}
	})
}
