package ghpin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	testToken = "test-token-made-by-the-test"
	testRepo  = "example-owner/config-repo"
)

// fakeGitHub is the GitHub API and the release download host, in one
// server. No test calls the real GitHub.
type fakeGitHub struct {
	t          *testing.T
	mu         sync.Mutex
	latestTag  string
	prerelease bool
	draft      bool
	postStatus int
	listStatus int
	tarballs   map[string][]byte // by CPU
	sums       string            // the checksums file; "" makes it from tarballs
	advisories []map[string]any
	advStatus  int
	issues     []map[string]any
	posts      int
	patches    int
	downloads  []string
	authOnDL   bool
}

func newFake(t *testing.T, latest string) *fakeGitHub {
	return &fakeGitHub{
		t:         t,
		latestTag: "v" + latest,
		tarballs:  map[string][]byte{"amd64": []byte("tarball amd64 " + latest), "arm64": []byte("tarball arm64 " + latest)},
		advisories: []map[string]any{
			{"ghsa_id": "GHSA-2222-3333-4444", "summary": "Old one", "severity": "high", "published_at": "2026-01-01T00:00:00Z"},
			{"ghsa_id": "GHSA-cccc-ffff-gggg", "summary": "Path problem in gh run download", "severity": "medium", "published_at": "2026-11-20T00:00:00Z"},
			{"ghsa_id": "GHSA-hhhh-jjjj-mmmm", "summary": "Bad check", "description": "gh attestation verify accepts a wrong bundle", "severity": "high", "published_at": "2026-11-01T00:00:00Z"},
		},
	}
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	version := strings.TrimPrefix(f.latestTag, "v")
	isAPI := strings.HasPrefix(r.URL.Path, "/api/")
	if isAPI && r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "no token", http.StatusUnauthorized)
		return
	}
	if !isAPI && r.Header.Get("Authorization") != "" {
		f.authOnDL = true
	}
	path := strings.TrimPrefix(r.URL.Path, "/api")
	js := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case isAPI && path == "/repos/cli/cli/releases/latest":
		js(map[string]any{"tag_name": f.latestTag, "prerelease": f.prerelease, "draft": f.draft, "name": "[click](https://evil.example)"})
	case isAPI && path == "/repos/cli/cli/releases/tags/v2.102.0":
		js(map[string]any{"tag_name": "v2.102.0", "published_at": "2026-10-15T00:00:00Z"})
	case isAPI && path == "/repos/cli/cli/security-advisories":
		if f.advStatus != 0 {
			http.Error(w, "no", f.advStatus)
			return
		}
		js(f.advisories)
	case isAPI && path == "/repos/"+testRepo+"/issues" && r.Method == http.MethodGet:
		if f.listStatus != 0 {
			http.Error(w, "no", f.listStatus)
			return
		}
		if r.URL.Query().Get("state") != "open" {
			http.Error(w, "want state=open", http.StatusBadRequest)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		lo, hi := (page-1)*100, page*100
		lo, hi = min(max(lo, 0), len(f.issues)), min(hi, len(f.issues))
		js(f.issues[lo:hi])
	case isAPI && path == "/repos/"+testRepo+"/issues" && r.Method == http.MethodPost:
		if f.postStatus != 0 {
			http.Error(w, "no", f.postStatus)
			return
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.posts++
		n := 100 + len(f.issues)
		f.issues = append(f.issues, map[string]any{"number": n, "title": in["title"], "body": in["body"], "user": map[string]any{"login": botLogin}})
		js(map[string]any{"number": n})
	case isAPI && strings.HasPrefix(path, "/repos/"+testRepo+"/issues/") && r.Method == http.MethodPatch:
		n, _ := strconv.Atoi(strings.TrimPrefix(path, "/repos/"+testRepo+"/issues/"))
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.patches++
		for _, is := range f.issues {
			if is["number"] == n {
				is["title"], is["body"] = in["title"], in["body"]
			}
		}
		js(map[string]any{"number": n})
	case !isAPI && strings.HasPrefix(path, "/cli/cli/releases/download/v"+version+"/"):
		name := strings.TrimPrefix(path, "/cli/cli/releases/download/v"+version+"/")
		f.downloads = append(f.downloads, name)
		if name == "gh_"+version+"_checksums.txt" {
			s := f.sums
			if s == "404" {
				http.NotFound(w, r)
				return
			}
			if s == "" {
				s = fmt.Sprintf("%s  gh_%s_linux_amd64.tar.gz\n%s  gh_%s_linux_arm64.tar.gz\n%s  gh_%s_macOS_arm64.zip\n",
					sum(f.tarballs["amd64"]), version, sum(f.tarballs["arm64"]), version, sum([]byte("mac")), version)
			}
			_, _ = w.Write([]byte(s))
			return
		}
		for a, b := range f.tarballs {
			if name == "gh_"+version+"_linux_"+a+".tar.gz" {
				_, _ = w.Write(b)
				return
			}
		}
		http.NotFound(w, r)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

// fakeGh writes a gh that passes or fails "gh attestation verify" and
// logs its arguments.
func fakeGh(t *testing.T, exit int) (path, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	dir := t.TempDir()
	path, log = filepath.Join(dir, "gh"), filepath.Join(dir, "log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\necho 'reason [x](https://evil.example)' >&2\nexit %d\n", log, exit)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, log
}

func run(t *testing.T, f *fakeGitHub, gh string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	var out bytes.Buffer
	err := Run(context.Background(), Config{
		InstallScript: filepath.Join("..", "..", "install.sh"),
		Repo:          testRepo,
		APIURL:        srv.URL + "/api",
		DownloadURL:   srv.URL,
		Token:         testToken,
		GhPath:        gh,
		TempDir:       t.TempDir(),
		HTTP:          srv.Client(),
		Out:           &out,
	})
	if strings.Contains(out.String(), testToken) || (err != nil && strings.Contains(err.Error(), testToken)) {
		t.Error("the token shows in the output or the error")
	}
	if f.authOnDL {
		t.Error("the token was sent to the download host")
	}
	return out.String(), err
}

func pinned(t *testing.T) Pin {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := ReadPin(b)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// newer is a version newer than the pin.
func newer(t *testing.T) string {
	p := pinned(t)
	m := versionRE.FindStringSubmatch(p.Version)
	minor, _ := strconv.Atoi(m[2])
	return fmt.Sprintf("%s.%d.1", m[1], minor+4)
}

func TestReadPin(t *testing.T) {
	p := pinned(t)
	if p.SHA256["amd64"] == p.SHA256["arm64"] {
		t.Error("the same SHA-256 for both CPUs")
	}
	good := "gh_version=2.102.0\ngh_sha256_amd64=" + strings.Repeat("a", 64) + "\ngh_sha256_arm64=" + strings.Repeat("b", 64) + "\n"
	if _, err := ReadPin([]byte(good)); err != nil {
		t.Fatalf("good pin: %v", err)
	}
	for name, s := range map[string]string{
		"no version":     strings.Replace(good, "gh_version=2.102.0\n", "", 1),
		"two versions":   good + "gh_version=2.103.0\n",
		"bad version":    strings.Replace(good, "2.102.0", "2.102.0-rc1", 1),
		"version $(cmd)": strings.Replace(good, "2.102.0", "$(id)", 1),
		"short sha":      strings.Replace(good, strings.Repeat("a", 64), "abc", 1),
		"no arm64":       strings.Replace(good, "gh_sha256_arm64", "x", 1),
	} {
		if _, err := ReadPin([]byte(s)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want int
	}{{"2.102.0", "2.102.0", 0}, {"2.106.1", "2.102.0", 1}, {"2.99.0", "2.102.0", -1}, {"3.0.0", "2.200.9", 1}} {
		if got := CompareVersions(tt.a, tt.b); got != tt.want {
			t.Errorf("CompareVersions(%s, %s) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

// TestUpToDate: the pinned gh is the newest, so the check opens nothing
// and downloads nothing.
func TestUpToDate(t *testing.T) {
	f := newFake(t, pinned(t).Version)
	gh, log := fakeGh(t, 0)
	out, err := run(t, f, gh)
	if err != nil {
		t.Fatal(err)
	}
	if f.posts+f.patches != 0 || len(f.downloads) != 0 {
		t.Errorf("posts %d, patches %d, downloads %v; want none", f.posts, f.patches, f.downloads)
	}
	if !strings.Contains(out, "up to date") {
		t.Errorf("output %q", out)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("gh ran")
	}
}

// TestOpensIssueThenNothing: a newer gh opens one issue with every part
// the issue needs; a second run with no new release opens nothing new.
func TestOpensIssueThenNothing(t *testing.T) {
	v := newer(t)
	pin := pinned(t)
	f := newFake(t, v)
	gh, log := fakeGh(t, 0)
	if _, err := run(t, f, gh); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || len(f.issues) != 1 {
		t.Fatalf("posts %d, want 1", f.posts)
	}
	is := f.issues[0]
	if is["title"] != "Update the pinned gh to "+v {
		t.Errorf("title %q", is["title"])
	}
	body := is["body"].(string)
	for _, want := range []string{
		Marker,
		"gh " + v + " is out. `install.sh` pins gh " + pin.Version + ".",
		"https://github.com/cli/cli/releases/tag/v" + v,
		sum(f.tarballs["amd64"]) + "  gh_" + v + "_linux_amd64.tar.gz",
		sum(f.tarballs["arm64"]) + "  gh_" + v + "_linux_arm64.tar.gz",
		"- `linux_amd64`: passed",
		"- `linux_arm64`: passed",
		"GHSA-cccc-ffff-gggg (medium, 2026-11-20)",
		"https://github.com/cli/cli/security/advisories/GHSA-hhhh-jjjj-mmmm",
		"docs/releasing.md",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the body has no %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "did not pass") {
		t.Error("the body has the warning, but every check passed")
	}
	if strings.Contains(body, "macOS_arm64") {
		t.Error("the body has the macOS line of the checksums file")
	}
	if strings.Contains(body, "GHSA-2222-3333-4444") {
		t.Error("the body has an advisory from before the pinned release")
	}
	if strings.Contains(body, "evil.example") {
		t.Error("the body has the release name from the API")
	}
	att, other := strings.Index(body, "GHSA-hhhh-jjjj-mmmm"), strings.Index(body, "GHSA-cccc-ffff-gggg")
	if att < 0 || other < 0 || att > other {
		t.Error("the advisory that names attestation is not first")
	}
	if !strings.Contains(body, "GHSA-hhhh-jjjj-mmmm (high, 2026-11-01) **attestation**") {
		t.Errorf("the attestation advisory is not marked:\n%s", body)
	}
	logged, _ := os.ReadFile(log)
	for _, a := range arches {
		if !strings.Contains(string(logged), "gh_"+v+"_linux_"+a+".tar.gz --repo cli/cli") {
			t.Errorf("gh did not verify linux_%s with --repo cli/cli: %q", a, logged)
		}
	}

	// The second run: the same release.
	out, err := run(t, f, gh)
	if err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.patches != 0 || len(f.issues) != 1 {
		t.Errorf("second run: posts %d, patches %d; want 1 and 0", f.posts, f.patches)
	}
	if !strings.Contains(out, "says this already") {
		t.Errorf("second run output %q", out)
	}
}

// TestUpdatesOpenIssue: a newer release updates the issue that the check
// opened before. An issue by a person with the same title, and a pull
// request, are not touched.
func TestUpdatesOpenIssue(t *testing.T) {
	v := newer(t)
	f := newFake(t, v)
	f.issues = []map[string]any{
		{"number": 7, "title": TitlePrefix + "9.9.9", "body": Marker + "\nby a person", "user": map[string]any{"login": "someone"}},
		{"number": 8, "title": TitlePrefix + "2.103.0", "body": Marker + "\nold", "user": map[string]any{"login": botLogin}, "pull_request": map[string]any{"url": "x"}},
		{"number": 9, "title": TitlePrefix + "2.103.0", "body": Marker + "\nold", "user": map[string]any{"login": botLogin}},
	}
	gh, _ := fakeGh(t, 0)
	out, err := run(t, f, gh)
	if err != nil {
		t.Fatal(err)
	}
	if f.posts != 0 || f.patches != 1 {
		t.Fatalf("posts %d, patches %d; want 0 and 1", f.posts, f.patches)
	}
	if f.issues[2]["title"] != TitlePrefix+v || f.issues[0]["body"] != Marker+"\nby a person" || f.issues[1]["body"] != Marker+"\nold" {
		t.Errorf("wrong issue changed: %v", f.issues)
	}
	if !strings.Contains(out, "Updated issue #9") {
		t.Errorf("output %q", out)
	}
}

// TestOutsideTextCannotInject: an advisory summary with a link, a
// mention, backticks and new lines stays inside one code span.
func TestOutsideTextCannotInject(t *testing.T) {
	f := newFake(t, newer(t))
	f.advisories = []map[string]any{{
		"ghsa_id":      "GHSA-mmmm-pppp-qqqq",
		"summary":      "x` [click](https://evil.example) @someone\n\n# Heading\n```\n<img src=x>\u202e",
		"severity":     "<b>critical</b>",
		"published_at": "2026-11-30T00:00:00Z",
	}}
	gh, _ := fakeGh(t, 0)
	if _, err := run(t, f, gh); err != nil {
		t.Fatal(err)
	}
	body := f.issues[0]["body"].(string)
	var line string
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, "- GHSA-mmmm-pppp-qqqq") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no advisory line:\n%s", body)
	}
	want := "- GHSA-mmmm-pppp-qqqq (unknown severity, 2026-11-30): ` x' [click](https://evil.example) @someone # Heading ''' <img src=x> `"
	if line != want {
		t.Errorf("line\n%q\nwant\n%q", line, want)
	}
	if strings.Contains(body, "\n# Heading") || strings.Contains(body, "<b>") || strings.Contains(body, "\u202e") {
		t.Errorf("outside text got out of its code span:\n%s", body)
	}
}

func TestDenies(t *testing.T) {
	v := newer(t)
	for _, tt := range []struct {
		name   string
		change func(f *fakeGitHub)
		want   string
	}{
		{"prerelease", func(f *fakeGitHub) { f.prerelease = true }, "not vX.Y.Z of a final release"},
		{"tag with text", func(f *fakeGitHub) { f.latestTag = "v" + v + " [x](y)" }, "not vX.Y.Z"},
		{"tag without v", func(f *fakeGitHub) { f.latestTag = v }, "not vX.Y.Z"},
		{"draft", func(f *fakeGitHub) { f.draft = true }, "not vX.Y.Z of a final release"},
		{"checksums too large", func(f *fakeGitHub) { f.sums = strings.Repeat("x", maxChecksum+1) }, "larger than"},
		{"no checksums file", func(f *fakeGitHub) { f.sums = "404" }, "HTTP 404"},
		{"cannot open the issue", func(f *fakeGitHub) { f.postStatus = http.StatusForbidden }, "cannot open the issue"},
		{"cannot list the issues", func(f *fakeGitHub) { f.listStatus = http.StatusForbidden }, "check the token's permissions"},
		{"no arm64 line", func(f *fakeGitHub) {
			f.sums = sum(f.tarballs["amd64"]) + "  gh_" + v + "_linux_amd64.tar.gz\n"
		}, "no line for linux_arm64"},
		{"two amd64 lines", func(f *fakeGitHub) {
			l := sum(f.tarballs["amd64"]) + "  gh_" + v + "_linux_amd64.tar.gz\n"
			f.sums = l + l + sum(f.tarballs["arm64"]) + "  gh_" + v + "_linux_arm64.tar.gz\n"
		}, "second line for linux_amd64"},
		{"bad sha line", func(f *fakeGitHub) {
			f.sums = "[x](y)  gh_" + v + "_linux_amd64.tar.gz\n" + sum(f.tarballs["arm64"]) + "  gh_" + v + "_linux_arm64.tar.gz\n"
		}, "bad or second line for linux_amd64"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, v)
			tt.change(f)
			gh, _ := fakeGh(t, 0)
			_, err := run(t, f, gh)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			if f.posts+f.patches != 0 || len(f.issues) != 0 {
				t.Error("an issue was written")
			}
		})
	}
}

// TestVerifyResults: the result of gh attestation verify for each tarball
// goes into the issue, and a failed or missing check never stops it.
func TestVerifyResults(t *testing.T) {
	v := newer(t)
	t.Run("gh fails", func(t *testing.T) {
		f := newFake(t, v)
		gh, _ := fakeGh(t, 1)
		out, err := run(t, f, gh)
		if !strings.Contains(out, "reason [x](https://evil.example)") {
			t.Errorf("the log has no reason from gh: %q", out)
		}
		if strings.Contains(f.issues[0]["body"].(string), "evil.example") {
			t.Error("gh's output went into the issue")
		}
		if err == nil || !strings.Contains(err.Error(), "did not pass") {
			t.Fatalf("error %v, want one", err)
		}
		if body := f.issues[0]["body"].(string); !strings.Contains(body, "- `linux_amd64`: failed\n") || !strings.Contains(body, "**A check below did not pass.") {
			t.Errorf("body:\n%s", body)
		}
	})
	t.Run("changed tarball", func(t *testing.T) {
		f := newFake(t, v)
		f.sums = sum([]byte("other")) + "  gh_" + v + "_linux_amd64.tar.gz\n" + sum(f.tarballs["arm64"]) + "  gh_" + v + "_linux_arm64.tar.gz\n"
		gh, log := fakeGh(t, 0)
		if _, err := run(t, f, gh); err == nil {
			t.Fatal("no error")
		}
		body := f.issues[0]["body"].(string)
		if !strings.Contains(body, "- `linux_amd64`: failed: the SHA-256 of the tarball is not the one in the checksums file") ||
			!strings.Contains(body, "- `linux_arm64`: passed") {
			t.Errorf("body:\n%s", body)
		}
		if logged, _ := os.ReadFile(log); strings.Contains(string(logged), "linux_amd64") {
			t.Error("gh ran on a tarball with the wrong SHA-256")
		}
	})
	t.Run("no gh", func(t *testing.T) {
		f := newFake(t, v)
		if _, err := run(t, f, ""); err == nil {
			t.Fatal("no error")
		}
		if body := f.issues[0]["body"].(string); !strings.Contains(body, "- `linux_amd64`: not run: no gh on the runner") {
			t.Errorf("body:\n%s", body)
		}
	})
}

// TestAdvisoryErrors: when the advisories cannot be read, the issue still
// gets written and says so, but the run fails so somebody looks.
func TestAdvisoryErrors(t *testing.T) {
	v := newer(t)
	for name, change := range map[string]func(f *fakeGitHub){
		"HTTP 403": func(f *fakeGitHub) { f.advStatus = http.StatusForbidden },
		"more than one page": func(f *fakeGitHub) {
			f.advisories = nil
			for i := 0; i < 100; i++ {
				f.advisories = append(f.advisories, map[string]any{"ghsa_id": "GHSA-2222-3333-4444", "summary": "x", "published_at": "2026-11-30T00:00:00Z"})
			}
		},
		"bad ID": func(f *fakeGitHub) {
			f.advisories = []map[string]any{{"ghsa_id": "[x](https://evil.example)", "published_at": "2026-11-30T00:00:00Z"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t, v)
			change(f)
			gh, _ := fakeGh(t, 0)
			_, err := run(t, f, gh)
			if err == nil {
				t.Fatal("no error")
			}
			if f.posts != 1 {
				t.Fatalf("posts %d, want 1", f.posts)
			}
			body := f.issues[0]["body"].(string)
			if !strings.Contains(body, "Could not read them") || strings.Contains(body, "](https://evil") {
				t.Errorf("body:\n%s", body)
			}
		})
	}
}

func TestBadRepo(t *testing.T) {
	err := Run(context.Background(), Config{Repo: "a/b/c", Out: &bytes.Buffer{}})
	if err == nil || !strings.Contains(err.Error(), "OWNER/NAME") {
		t.Fatalf("error %v", err)
	}
}

// TestEditedIssueAndPages: the open issue is found on the second page of
// open issues, and an issue that an edit on github.com stored with CRLF
// line ends is not sent again.
func TestEditedIssueAndPages(t *testing.T) {
	v := newer(t)
	f := newFake(t, v)
	gh, _ := fakeGh(t, 0)
	for i := 0; i < 150; i++ {
		f.issues = append(f.issues, map[string]any{"number": i + 1, "title": "other", "body": "x", "user": map[string]any{"login": "someone"}})
	}
	if _, err := run(t, f, gh); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 {
		t.Fatalf("posts %d, want 1", f.posts)
	}
	last := f.issues[len(f.issues)-1]
	last["body"] = strings.ReplaceAll(last["body"].(string), "\n", "\r\n") + "\r\n"
	if _, err := run(t, f, gh); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.patches != 0 {
		t.Errorf("second run: posts %d, patches %d; want 1 and 0", f.posts, f.patches)
	}
}
