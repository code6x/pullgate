package state

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const goodCounts = `"version":1,"ok":5,"changed":2,"failed":1,"skipped":0`

func TestParseSummary(t *testing.T) {
	s, err := ParseSummary([]byte("{" + goodCounts + `,"changed_steps":["web : install","задача"],"failed_steps":["db : start"]}` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := &Summary{Version: 1, OK: 5, Changed: 2, Failed: 1, ChangedSteps: []string{"web : install", "задача"}, FailedSteps: []string{"db : start"}}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("got %+v", s)
	}
	if _, err := ParseSummary([]byte("{" + goodCounts + "}")); err != nil {
		t.Fatalf("the lists are optional: %v", err)
	}
}

// TestParseSummaryRefuses: each bad file is refused, and the error never
// quotes the file.
func TestParseSummaryRefuses(t *testing.T) {
	const secret = "hunter2"
	names := func(key string, l ...string) string {
		b, _ := json.Marshal(l)
		return fmt.Sprintf(`{%s,%q:%s}`, goodCounts, key, b)
	}
	many := strings.Split(strings.Repeat("x,", MaxSummarySteps)+"x", ",")
	for name, in := range map[string]string{
		"empty":              "",
		"text":               secret,
		"a list":             `["` + secret + `"]`,
		"null":               "null",
		"cut off":            "{" + goodCounts + `,"changed_steps":["` + secret,
		"more after it":      "{" + goodCounts + "}\n" + secret,
		"an unknown key":     "{" + goodCounts + `,"` + secret + `":"x"}`,
		"an error text":      "{" + goodCounts + `,"reason":"` + secret + `"}`,
		"a key in capitals":  `{"version":1,"OK":1,"changed":0,"failed":0,"skipped":0}`,
		"no version":         `{"ok":1,"changed":0,"failed":0,"skipped":0}`,
		"version 2":          `{"version":2,"ok":1,"changed":0,"failed":0,"skipped":0}`,
		"a missing count":    `{"version":1,"ok":1,"changed":0,"failed":0}`,
		"a negative count":   `{"version":1,"ok":-1,"changed":0,"failed":0,"skipped":0}`,
		"a huge count":       `{"version":1,"ok":1000001,"changed":0,"failed":0,"skipped":0}`,
		"a text count":       `{"version":1,"ok":"` + secret + `","changed":0,"failed":0,"skipped":0}`,
		"a fraction":         `{"version":1,"ok":1.5,"changed":0,"failed":0,"skipped":0}`,
		"names, count 0":     `{"version":1,"ok":1,"changed":0,"failed":0,"skipped":0,"changed_steps":["` + secret + `"]}`,
		"too many names":     names("changed_steps", many...),
		"an empty name":      names("failed_steps", ""),
		"a long name":        names("changed_steps", strings.Repeat("ж", MaxSummaryName+1)),
		"a newline":          names("changed_steps", "a\n"+secret),
		"a terminal escape":  names("failed_steps", "\x1b[31m"+secret),
		"a bidi control":     names("failed_steps", "\u202e"+secret),
		"a zero-width space": names("failed_steps", "a\u200b"+secret),
		"not UTF-8":          "{" + goodCounts + `,"failed_steps":["` + secret + "\xff" + `"]}`,
		"too large":          "{" + goodCounts + "}" + strings.Repeat(" ", MaxSummaryFile),
	} {
		_, err := ParseSummary([]byte(in))
		if err == nil {
			t.Errorf("%s: taken", name)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error quotes the file: %v", name, err)
		}
	}
}
