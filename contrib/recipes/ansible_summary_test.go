//go:build linux

package recipes_test

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/state"
)

// Tests of the summary that apply writes to PULLGATE_SUMMARY_FILE
// (code6x/pullgate#153). Every secret of the test data holds this text.
const ansibleSecret = "S3CRET"

const (
	noName  = "(a task with no plain name in the repo)"
	stopped = "(ansible-playbook stopped before its end)"
)

// secretTree is the repo of testdata/ansible/tree.
func secretTree(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("testdata", "ansible", "tree")
	files := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		files[rel] = string(must(os.ReadFile(p)))
		return err
	})
	if err != nil || len(files) < 5 {
		t.Fatalf("the test data: %v %v", files, err)
	}
	return files
}

// recorded is the path of testdata/ansible/NAME.txt.
func recorded(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("testdata", "ansible", name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// applySummary runs apply with a new summary file, and returns what root
// would keep of it (nil: apply wrote none).
func (h *host) applySummary(tree string, env map[string]string) (s *state.Summary, raw, out string, code int) {
	h.t.Helper()
	f := filepath.Join(h.base, "summary.json")
	write(h.t, f, "", 0o600)
	e := map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SUMMARY_FILE": f}
	for k, v := range env {
		e[k] = v
	}
	out, code = h.run("apply", e)
	raw = string(must(os.ReadFile(f)))
	if raw == "" {
		return nil, raw, out, code
	}
	s, err := state.ParseSummary([]byte(raw))
	if err != nil {
		h.t.Fatalf("root drops the summary: %v\n%s", err, raw)
	}
	return s, raw, out, code
}

func (h *host) logFile(text string) string {
	p := filepath.Join(h.base, "ansible.out")
	write(h.t, p, text, 0o644)
	return p
}

// siteSummary is the summary of testdata/ansible/site.txt.
var siteSummary = &state.Summary{
	Version: 1, OK: 13, Changed: 9, Failed: 1, Skipped: 1,
	ChangedSteps: []string{"web : install the config", "web : a loop over secrets", "web : a hidden task",
		"web : set the password {{ secret }}", "web : command", noName, "a warning"},
	FailedSteps: []string{"start the database"},
}

// TestAnsibleSummaryHasNoSecret: the real output of Ansible for a playbook
// with a secret in every place. The counts and the names of the tasks as
// the repo writes them come into the summary, and no secret.
func TestAnsibleSummaryHasNoSecret(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	tree := h.tree(secretTree(t))
	failed := func(dry string, ok int, name string) *state.Summary {
		return &state.Summary{Version: 1, OK: ok, Failed: 1, ChangedSteps: []string{}, FailedSteps: []string{dry + name}}
	}
	for _, c := range []struct {
		file, name string
		run        *state.Summary
	}{
		{"site", "start the database", siteSummary},
		{"nolog", "a hidden failure", failed("", 1, "a hidden failure")},
		{"loopfail", "a loop that fails", failed("", 1, "a loop that fails")},
		// Two playbooks in one run, in colour: a recap after each one.
		{"two-colour", "the failure of {{ secret }}", &state.Summary{Version: 1, OK: 4, Changed: 2, Failed: 1,
			ChangedSteps: []string{"the first change", "the second change"}, FailedSteps: []string{"the failure of {{ secret }}"}}},
	} {
		log := recorded(t, c.file)
		if c.file != "nolog" && !strings.Contains(string(must(os.ReadFile(log))), ansibleSecret) {
			t.Fatalf("%s: the test data has no secret", c.file)
		}
		report := filepath.Join(h.base, c.file+".report")
		got, raw, _, code := h.applySummary(tree, map[string]string{"FAKE_RUN_OUT": log, "FAKE_RUN_RC": "2", "PULLGATE_REPORT_FILE": report})
		// The report has the host lines of the last recap, and nothing else.
		if r := string(must(os.ReadFile(report))); !regexp.MustCompile(`(?m)^example-host : ok=\d+ changed=\d+ [a-z0-9= ]*failed=1 [a-z0-9= ]*$`).MatchString(r) ||
			strings.Count(r, "example-host :") != 1 || strings.Contains(r, ansibleSecret) || strings.Contains(r, "FAILED") || strings.Contains(r, "\x1b") {
			t.Errorf("%s: the report:\n%s", c.file, r)
		}
		if code != 1 || !reflect.DeepEqual(got, c.run) {
			t.Errorf("%s: code %d\ngot  %+v\nwant %+v", c.file, code, got, c.run)
		}
		if strings.Contains(raw, ansibleSecret) {
			t.Errorf("%s: a secret in the summary: %s", c.file, raw)
		}
		// The same output of a dry run that failed: nothing changed.
		got, raw, out, code := h.applySummary(tree, map[string]string{"FAKE_DRIFT_OUT": log, "FAKE_DRY_RC": "2"})
		if want := failed("dry run: ", 0, c.name); code != 1 || !reflect.DeepEqual(got, want) || !strings.Contains(out, "The real run did not start") {
			t.Errorf("%s, dry run: code %d\ngot  %+v\nwant %+v", c.file, code, got, want)
		}
		if strings.Contains(raw, ansibleSecret) {
			t.Errorf("%s, dry run: a secret in the summary: %s", c.file, raw)
		}
	}
}

// TestAnsibleSummaryWithRealAnsible runs the same playbook with the
// ansible-playbook of this host, when there is one.
func TestAnsibleSummaryWithRealAnsible(t *testing.T) {
	t.Parallel()
	ap, err := exec.LookPath("ansible-playbook")
	if err != nil {
		t.Skip("no ansible-playbook on this host; TestAnsibleSummaryHasNoSecret uses its recorded output")
	}
	h := newAnsibleHost(t, "")
	write(t, h.docker, "#!/bin/sh\nLC_ALL=C.UTF-8 exec '"+ap+"' \"$@\"\n", 0o755)
	out := filepath.Join(h.base, "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	got, raw, log, code := h.applySummary(h.tree(secretTree(t)), map[string]string{"OUT": out})
	if strings.Contains(raw, ansibleSecret) {
		t.Fatalf("a secret in the summary: %s", raw)
	}
	if code != 1 || !strings.Contains(log, ansibleSecret) || got == nil || !reflect.DeepEqual(got.FailedSteps, siteSummary.FailedSteps) || !reflect.DeepEqual(got.ChangedSteps, siteSummary.ChangedSteps) || got.Changed != siteSummary.Changed {
		t.Fatalf("code %d, got %+v, want %+v\n%s", code, got, siteSummary, log)
	}
}

// TestAnsibleSummaryNames: a name goes into the summary only as the YAML
// files of the commit write it.
func TestAnsibleSummaryNames(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	long := strings.Repeat("ж", 150)
	tree := h.tree(repo(map[string]string{
		"site.yml": "- hosts: all\n  tasks:\n" +
			"    - {name: plain, debug: }\n    - {name: \"for {{ a }}\", debug: }\n    - {name: \"x {{ a }}\", debug: }\n    - {name: \"{{ a }} y\", debug: }\n" +
			"    - {name: \"{% if a %}b{% endif %}\", debug: }\n    - {name: \"esc \\a \\u202e z\", debug: }\n    - {name: " + long + ", debug: }\n    - {name: for free, include_tasks: more/included.yml}\n    - {name: \"bad \\ufffd\", debug: }\n    - {name: \"  \", debug: }\n    - ansible.builtin.copy: {}\n",
		"group_vars/prod.yml":       "users:\n  - name: S3CRET-user\n",
		"accounts.yml":              "- name: S3CRET-account\n  S3CRETkey: 1\n  s3cretkey: 1\n",
		"more/included.yml":         "- name: in an included file\n  debug:\n",
		"roles/web/vars/main.yml":   "users:\n  - name: S3CRET-user\n",
		"roles/web/tasks/main.yml":  "- name: in a role\n  debug:\n",
		"roles/web/tasks/vault.yml": "$ANSIBLE_VAULT;1.1;AES256\n616263\n",
	}))
	for header, want := range map[string]string{
		"plain":                   "plain",
		"for free":                noName, // a name of its own, or "for {{ a }}"
		"bad \ufffd":              "bad ?",
		"for S3CRET":              "for {{ a }}",
		"x S3CRET":                "x {{ a }}",
		"x S3CRET y":              noName, // two names fit
		"b":                       noName,
		"S3CRET":                  noName,
		"S3CRET-user":             noName, // vars are no tasks
		"  ":                      noName,
		"S3CRET-account":          noName, // a list of data
		"s3cretkey":               noName,
		"in an included file":     "in an included file",
		"web : in a role":         "web : in a role",
		"S3CRET : in a role":      noName, // no role of the repo
		"plain S3CRET=1":          noName,
		"copy S3CRET":             noName,
		"ansible.builtin.copy":    "ansible.builtin.copy",
		"Gathering Facts":         "Gathering Facts",
		"esc \a \u202e z":         "esc ? ? z",
		long:                      strings.Repeat("ж", 99) + "…",
		"S3CRET] ****\nTASK [b":   noName,
		"for S3CRET\nand S3CRET2": noName,
	} {
		log := h.logFile("PLAY [all] ****\n\nTASK [" + header + "] *****\nchanged: [example-host] => (item=S3CRET)\n\nPLAY RECAP ****\nexample-host : ok=1 changed=1 unreachable=0 failed=0 skipped=0 rescued=0 ignored=0\n")
		got, raw, out, code := h.applySummary(tree, map[string]string{"FAKE_RUN_OUT": log})
		if code != 0 || got == nil || !reflect.DeepEqual(got.ChangedSteps, []string{want}) || strings.Contains(raw, ansibleSecret) {
			t.Errorf("%q: code %d, got %+v, want %q\n%s", header, code, got, want, out)
		}
	}
}

// TestAnsibleSummaryOfTwoHosts: "...ignoring" belongs to the result
// before it, so the real failure of the other host keeps its name.
func TestAnsibleSummaryOfTwoHosts(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	tree := h.tree(repo(map[string]string{"site.yml": "- hosts: all\n  tasks:\n    - {name: early, debug: }\n    - {name: both, debug: }\n"}))
	got, _, _, code := h.applySummary(tree, map[string]string{"FAKE_RUN_RC": "2", "FAKE_RUN_OUT": h.logFile(
		"PLAY [all] ****\nTASK [early] ****\nfatal: [b]: FAILED! => {}\nTASK [both] ****\nfatal: [b]: FAILED! => {}\nfatal: [a]: FAILED! => {}\n...ignoring\n" +
			"PLAY RECAP ****\na : ok=2 changed=0 unreachable=0 failed=0 skipped=0 rescued=0 ignored=1\nb : ok=1 changed=0 unreachable=1 failed=0 skipped=0 rescued=1 ignored=0\n")})
	if want := (&state.Summary{Version: 1, OK: 3, Failed: 1, ChangedSteps: []string{}, FailedSteps: []string{"both"}}); code != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("code %d, got %+v, want %+v", code, got, want)
	}
}

// TestAnsibleSummaryOfAStoppedRun: the second playbook stops with no recap
// of its own. The recap of the first one is not the end of the run.
func TestAnsibleSummaryOfAStoppedRun(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	tree := h.tree(repo(map[string]string{"site.yml": "- hosts: all\n  tasks:\n    - {name: one, debug: }\n    - {name: two, debug: }\n"}))
	log := "PLAY [all] ****\nTASK [one] ****\nchanged: [a]\nPLAY RECAP ****\na : ok=1 changed=1 unreachable=0 failed=0 skipped=0\n" +
		"PLAY [all] ****\nTASK [two] ****\nchanged: [a] => (item=S3CRET)\nchanged: [a] => (item=S3CRET2)\nERROR! S3CRET\n"
	got, _, _, code := h.applySummary(tree, map[string]string{"FAKE_RUN_RC": "4", "FAKE_RUN_OUT": h.logFile(log)})
	if want := (&state.Summary{Version: 1, OK: 2, Changed: 2, Failed: 1, ChangedSteps: []string{"one", "two"}, FailedSteps: []string{stopped}}); code != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("code %d, got %+v, want %+v", code, got, want)
	}
	// The report does not show the recap of the first one as the end.
	report := filepath.Join(h.base, "report")
	h.applySummary(tree, map[string]string{"FAKE_RUN_RC": "4", "FAKE_RUN_OUT": h.logFile(log), "PULLGATE_REPORT_FILE": report})
	if r, _ := os.ReadFile(report); strings.Contains(string(r), "a : ok=1") {
		t.Fatalf("the report has an old recap:\n%s", r)
	}
	// A loop with a changed item and a failed one is a failed task only.
	log = "PLAY [all] ****\nTASK [one] ****\nchanged: [a]\nTASK [two] ****\nchanged: [a] => (item=1)\nfailed: [a] (item=2) => S3CRET\nPLAY RECAP ****\na : ok=1 changed=1 unreachable=0 failed=1 skipped=0\n"
	got, _, _, _ = h.applySummary(tree, map[string]string{"FAKE_RUN_RC": "2", "FAKE_RUN_OUT": h.logFile(log)})
	if want := (&state.Summary{Version: 1, OK: 1, Changed: 1, Failed: 1, ChangedSteps: []string{"one"}, FailedSteps: []string{"two"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("a loop: got %+v, want %+v", got, want)
	}
}

// TestAnsibleSummaryHostileNames: names made to be slow to compare do not
// hold the apply.
func TestAnsibleSummaryHostileNames(t *testing.T) {
	h := newAnsibleHost(t, "")
	yml := "- hosts: all\n  tasks:\n    - {name: one, debug: }\n    - {name: \"" + strings.Repeat("{{ ", 100000) + "\", debug: }\n"
	for i := range 200 {
		yml += "    - {name: \"" + strings.Repeat("{{ a }}a", 30) + strings.Repeat("b", i%50) + "\", debug: }\n"
	}
	start := time.Now()
	got, _, _, code := h.applySummary(h.tree(repo(map[string]string{"site.yml": yml})), map[string]string{"FAKE_RUN_OUT": h.logFile(
		"PLAY [all] ****\nTASK [one] ****\nchanged: [a]\nPLAY RECAP ****\na : ok=1 changed=1 unreachable=0 failed=0 skipped=0\n")})
	if code != 0 || got == nil || !reflect.DeepEqual(got.ChangedSteps, []string{"one"}) || time.Since(start) > 30*time.Second {
		t.Fatalf("code %d after %s: %+v", code, time.Since(start), got)
	}
}

// TestAnsibleNamesAreCleanForRoot: pullgate drops the whole summary when
// message.Clean changes a name, so the recipe must replace at least the same
// characters.
func TestAnsibleNamesAreCleanForRoot(t *testing.T) {
	h := newAnsibleHost(t, "")
	out, err := exec.Command(python, "-I", "-c", `
import importlib.util, sys
spec = importlib.util.spec_from_file_location("recipe", sys.argv[1])
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
for i in range(sys.maxunicode + 1):
    s = "a" + chr(i) + "b"
    if not 0xd800 <= i <= 0xdfff and m.plain_name(s) == s:
        print(i)
`, filepath.Join(h.recipe, "ansible.py")).Output()
	if err != nil {
		t.Fatal(err)
	}
	kept := strings.Fields(string(out))
	if len(kept) < 100000 {
		t.Fatalf("only %d characters stay", len(kept))
	}
	for _, k := range kept {
		i, err := strconv.Atoi(k)
		if err != nil {
			t.Fatal(err)
		}
		if s := "a" + string(rune(i)) + "b"; message.Clean(s) != s {
			t.Errorf("the recipe keeps %U, and root drops the summary", i)
		}
	}
}

// TestAnsibleSummaryFitsTheLimits: many long names are cut to what root
// takes; the counts stay.
func TestAnsibleSummaryFitsTheLimits(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	var yml, log strings.Builder
	yml.WriteString("- hosts: all\n  tasks:\n")
	log.WriteString("PLAY [all] ****\n")
	for i := range 60 {
		n := string(rune('a'+i%26)) + string(rune('a'+i/26)) + strings.Repeat("ж", 97)
		yml.WriteString("    - {name: " + n + ", debug: }\n")
		res := "changed: [example-host]\n"
		if i >= 30 {
			res = "fatal: [example-host]: FAILED! => {}\n"
		}
		log.WriteString("TASK [" + n + "] ****\n" + res)
	}
	log.WriteString("PLAY RECAP ****\nexample-host : ok=30 changed=30 unreachable=0 failed=30\n")
	got, raw, _, code := h.applySummary(h.tree(repo(map[string]string{"site.yml": yml.String()})), map[string]string{"FAKE_RUN_OUT": h.logFile(log.String()), "FAKE_RUN_RC": "2"})
	if code != 1 || got == nil || got.Changed != 30 || got.Failed != 30 || len(got.ChangedSteps) < 8 || len(got.FailedSteps) < 8 || len(raw) > state.MaxSummaryFile {
		t.Fatalf("code %d, %d bytes: %+v", code, len(raw), got)
	}
}

// TestAnsibleSummaryNeverChangesTheApply: with no summary, a summary file
// that cannot be written, or an output that nobody can read, apply ends as
// before.
func TestAnsibleSummaryNeverChangesTheApply(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	tree := h.tree(secretTree(t))
	const dropped = "no summary: the names of the tasks, the output of ansible-playbook or the summary file could not be used. The apply is not changed."
	strange := h.logFile("{\"plays\": \"S3CRET\"}\n")
	got, _, out, code := h.applySummary(tree, map[string]string{"FAKE_RUN_OUT": strange})
	if got != nil || code != 0 || strings.Count(out, dropped) != 1 {
		t.Fatalf("an unknown output: code %d, %+v\n%s", code, got, out)
	}
	// The same for a recap that this code cannot read.
	if got, _, _, code := h.applySummary(tree, map[string]string{"FAKE_RUN_OUT": h.logFile("PLAY RECAP ****\n* host example-host\n")}); got != nil || code != 0 {
		t.Fatalf("an unknown recap: code %d, %+v", code, got)
	}
	strange = h.logFile("{\"plays\": \"S3CRET\"}\n")
	// It failed with no recap: a fixed text says so.
	got, raw, _, code := h.applySummary(tree, map[string]string{"FAKE_RUN_OUT": strange, "FAKE_RUN_RC": "4"})
	if code != 1 || got == nil || got.Failed != 1 || !reflect.DeepEqual(got.FailedSteps, []string{stopped}) || strings.Contains(raw, ansibleSecret) {
		t.Fatalf("no recap: code %d, %+v", code, got)
	}
	// A folder in the place of the file: it cannot be written.
	for rc, want := range map[string]int{"0": 0, "2": 1} {
		out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SUMMARY_FILE": h.base,
			"FAKE_RUN_OUT": recorded(t, "site"), "FAKE_RUN_RC": rc})
		if code != want || strings.Count(out, dropped) != 1 {
			t.Fatalf("rc %s: code %d, want %d\n%s", rc, code, want, out)
		}
	}
	// A FIFO or a link in its place: no wait, and nothing written through it.
	other := filepath.Join(h.base, "other")
	write(t, other, "keep", 0o600)
	fifo, link := filepath.Join(h.base, "fifo"), filepath.Join(h.base, "link")
	if err := errors.Join(syscall.Mkfifo(fifo, 0o600), os.Symlink(other, link)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fifo, link} {
		out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SUMMARY_FILE": p})
		if code != 0 || strings.Count(out, dropped) != 1 || string(must(os.ReadFile(other))) != "keep" {
			t.Fatalf("%s: code %d\n%s", p, code, out)
		}
	}
	// An older pullgate, or a rollback: no file, no word about it.
	if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tree}); code != 0 || strings.Contains(out, "summary") {
		t.Fatalf("no summary file: code %d\n%s", code, out)
	}
}
