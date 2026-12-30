// Package ghpin is the monthly check of the gh that install.sh pins
// (.github/workflows/gh-pin.yml, docs/releasing.md "Move the pinned gh").
//
// It reads gh_version from install.sh, asks the GitHub API for the newest
// release of cli/cli and for the advisories of cli/cli published since the
// pinned release, and, when a newer gh is out, opens one issue or updates
// the open one. It never changes install.sh: a person checks the new
// SHA-256s and moves the pin by hand.
//
// All text from outside (the API answers, the checksums file, gh's output)
// is checked against a strict pattern before it goes into the issue, or put
// in a code span with no backticks, so it cannot add links, mentions or
// Markdown to the issue.
package ghpin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Marker is in the body of every issue that the check opens. With the
// author, it finds the open issue to update.
const Marker = "<!-- pullgate gh-pin check -->"

// TitlePrefix starts the title of the issue.
const TitlePrefix = "Update the pinned gh to "

// botLogin is the author of issues made with GITHUB_TOKEN.
const botLogin = "github-actions[bot]"

// Limits of what the check reads.
const (
	maxAPI      = 8 << 20
	maxChecksum = 1 << 20
	maxTarball  = 256 << 20
	maxSummary  = 200
)

// Config is what the check needs. The tests point the URLs at a fake
// server and GhPath at a fake gh.
type Config struct {
	InstallScript string // path of install.sh
	Repo          string // OWNER/NAME where the issue goes
	APIURL        string // https://api.github.com
	DownloadURL   string // https://github.com
	Token         string // sent only to APIURL; never printed
	GhPath        string // gh for "gh attestation verify"; "" skips that check
	TempDir       string // where the tarballs go; "" means os.TempDir()
	HTTP          *http.Client
	Out           io.Writer // the log of the run
}

var (
	versionRE  = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)
	sha256RE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ghsaRE     = regexp.MustCompile(`^GHSA(-[23456789cfghjmpqrvwx]{4}){3}$`)
	repoRE     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	severities = map[string]bool{"low": true, "medium": true, "high": true, "critical": true}
	arches     = []string{"amd64", "arm64"}
)

// Pin is the gh that install.sh pins.
type Pin struct {
	Version string
	SHA256  map[string]string // by CPU: amd64, arm64
}

// ReadPin reads gh_version and the two SHA-256s from install.sh. Each must
// be on exactly one line, as TestPinnedGh checks.
func ReadPin(script []byte) (Pin, error) {
	value := func(name string, re *regexp.Regexp) (string, error) {
		m := regexp.MustCompile(`(?m)^`+name+`=(\S*)$`).FindAllSubmatch(script, -1)
		if len(m) != 1 {
			return "", fmt.Errorf("install.sh has %d lines %s=..., want 1; fix install.sh", len(m), name)
		}
		v := string(m[0][1])
		if !re.MatchString(v) {
			return "", fmt.Errorf("install.sh: %s=%q is not in the right format; fix install.sh", name, v)
		}
		return v, nil
	}
	p := Pin{SHA256: map[string]string{}}
	var err error
	if p.Version, err = value("gh_version", versionRE); err != nil {
		return Pin{}, err
	}
	for _, a := range arches {
		if p.SHA256[a], err = value("gh_sha256_"+a, sha256RE); err != nil {
			return Pin{}, err
		}
	}
	return p, nil
}

// CompareVersions returns -1, 0 or 1. Both must match versionRE.
func CompareVersions(a, b string) int {
	pa, pb := versionRE.FindStringSubmatch(a), versionRE.FindStringSubmatch(b)
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Advisory is a published security advisory of cli/cli.
type Advisory struct {
	ID          string
	Severity    string
	Summary     string
	Published   time.Time
	Attestation bool // the summary or the description names attestation
}

// Tarball is the result for one CPU.
type Tarball struct {
	Arch   string
	SHA256 string
	Verify string // "passed", "failed", or "not run: why"
}

// Report is everything that goes into the issue.
type Report struct {
	Pinned          string
	Latest          string
	Tarballs        []Tarball
	Advisories      []Advisory
	AdvisoriesError string // set when the advisories could not be read
}

// AllPassed says whether gh attestation verify passed for every tarball.
func (r Report) AllPassed() bool {
	for _, t := range r.Tarballs {
		if t.Verify != "passed" {
			return false
		}
	}
	return true
}

// Title is the issue title.
func (r Report) Title() string { return TitlePrefix + r.Latest }

// ReleaseURL is the link to the release. It is made from the checked
// version, never taken from the API answer.
func ReleaseURL(version string) string {
	return "https://github.com/cli/cli/releases/tag/v" + version
}

// Body is the issue body. Every value in it is checked or cleaned.
func (r Report) Body() string {
	var b strings.Builder
	b.WriteString(Marker + "\n")
	if !r.AllPassed() {
		b.WriteString("**A check below did not pass. Do not use these SHA-256s before you find out why.**\n\n")
	}
	fmt.Fprintf(&b, "gh %s is out. `install.sh` pins gh %s.\n\n", r.Latest, r.Pinned)
	fmt.Fprintf(&b, "Release: %s\n\n", ReleaseURL(r.Latest))
	fmt.Fprintf(&b, "## SHA-256 from `gh_%s_checksums.txt`\n\n```\n", r.Latest)
	for _, t := range r.Tarballs {
		fmt.Fprintf(&b, "%s  gh_%s_linux_%s.tar.gz\n", t.SHA256, r.Latest, t.Arch)
	}
	b.WriteString("```\n\n")
	b.WriteString("## `gh attestation verify --repo cli/cli` on the runner\n\n")
	b.WriteString("A help only: whoever moves the pin checks again.\n\n")
	for _, t := range r.Tarballs {
		fmt.Fprintf(&b, "- `linux_%s`: %s\n", t.Arch, t.Verify)
	}
	fmt.Fprintf(&b, "\n## Advisories of cli/cli published since gh %s came out\n\n", r.Pinned)
	switch {
	case r.AdvisoriesError != "":
		fmt.Fprintf(&b, "Could not read them: %s. Look at https://github.com/cli/cli/security/advisories by hand.\n", codeSpan(r.AdvisoriesError))
	case len(r.Advisories) == 0:
		b.WriteString("None.\n")
	default:
		b.WriteString("Those that name attestation come first.\n\n")
		for _, a := range r.Advisories {
			att := ""
			if a.Attestation {
				att = " **attestation**"
			}
			fmt.Fprintf(&b, "- %s (%s, %s)%s: %s\n  https://github.com/cli/cli/security/advisories/%s\n",
				a.ID, a.Severity, a.Published.UTC().Format("2006-01-02"), att, codeSpan(a.Summary), a.ID)
		}
	}
	b.WriteString("\n## Move the pin\n\n")
	b.WriteString("Follow docs/releasing.md, \"Move the pinned gh\": change `gh_version`, `gh_sha256_amd64` and `gh_sha256_arm64` in `install.sh` together, check each tarball with `gh attestation verify --repo cli/cli` yourself, and run the tests. Do not copy the SHA-256s above without your own check. Move the pin in `install-macos.sh` too: the version, and the SHA-256s of its two macOS zip files.\n")
	return b.String()
}

// codeSpan puts outside text in a Markdown code span: no links, mentions
// or formatting work inside it. Backticks, control characters and line
// breaks are taken out, and the text is cut to maxSummary runes.
func codeSpan(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxSummary {
			b.WriteString("...")
			break
		}
		switch {
		case r == '`':
			b.WriteRune('\'')
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		case !unicode.IsPrint(r) || unicode.Is(unicode.Cf, r):
			continue
		default:
			b.WriteRune(r)
		}
		n++
	}
	t := strings.Join(strings.Fields(b.String()), " ")
	if t == "" {
		t = "(no summary)"
	}
	return "` " + t + " `"
}

// Run is the whole check. It returns an error when the check could not be
// done; the workflow run then fails, so somebody looks at it.
func Run(ctx context.Context, cfg Config) error {
	if !repoRE.MatchString(cfg.Repo) {
		return fmt.Errorf("the repository %q is not OWNER/NAME; set GITHUB_REPOSITORY or -repo", cfg.Repo)
	}
	script, err := os.ReadFile(cfg.InstallScript)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w; run from the root of the repository or give -install", cfg.InstallScript, err)
	}
	pin, err := ReadPin(script)
	if err != nil {
		return err
	}
	logf(cfg.Out, "install.sh pins gh %s.\n", pin.Version)

	latest, err := latestVersion(ctx, cfg)
	if err != nil {
		return err
	}
	logf(cfg.Out, "The newest gh release is %s.\n", latest)
	if CompareVersions(latest, pin.Version) <= 0 {
		logf(cfg.Out, "The pin is up to date. Nothing to do.\n")
		return nil
	}

	r := Report{Pinned: pin.Version, Latest: latest}
	sums, err := checksums(ctx, cfg, latest)
	if err != nil {
		return err
	}
	for _, a := range arches {
		t := Tarball{Arch: a, SHA256: sums[a]}
		t.Verify = verifyTarball(ctx, cfg, latest, a, sums[a])
		logf(cfg.Out, "gh attestation verify, linux_%s: %s\n", a, t.Verify)
		r.Tarballs = append(r.Tarballs, t)
	}
	r.Advisories, err = advisories(ctx, cfg, pin.Version)
	if err != nil {
		r.AdvisoriesError = err.Error()
		logf(cfg.Out, "Cannot read the advisories: %v\n", err)
	}
	if err := upsertIssue(ctx, cfg, r); err != nil {
		return err
	}
	if !r.AllPassed() {
		return errors.New("the issue is written, but gh attestation verify did not pass for every tarball; see the log above")
	}
	if r.AdvisoriesError != "" {
		return errors.New("the issue is written, but the advisories could not be read; see the log above")
	}
	return nil
}

// logf writes one line of the log of the run. A failed write of the log
// does not change the result of the check.
func logf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

// apiGet reads one JSON answer of the API into v.
func apiGet(ctx context.Context, cfg Config, path string, v any) error {
	return apiDo(ctx, cfg, http.MethodGet, path, nil, v)
}

func apiDo(ctx context.Context, cfg Config, method, path string, body any, v any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(cfg.APIURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := cfg.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w; check the network and try again", method, path, redact(err, cfg.Token))
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAPI+1))
	if err != nil {
		return fmt.Errorf("%s %s: cannot read the answer: %w", method, path, err)
	}
	if len(data) > maxAPI {
		return fmt.Errorf("%s %s: the answer is larger than %d bytes", method, path, maxAPI)
	}
	if resp.StatusCode/100 != 2 {
		hint := "look at it on github.com/cli/cli by hand"
		if strings.HasPrefix(path, "/repos/"+cfg.Repo+"/") {
			hint = "check the token's permissions (contents: read, issues: write) and try again"
		}
		return fmt.Errorf("%s %s: HTTP %d; %s", method, path, resp.StatusCode, hint)
	}
	if v == nil {
		return nil
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s %s: the answer is not the JSON that was expected: %w", method, path, err)
	}
	return nil
}

// redact takes the token out of an error text.
func redact(err error, token string) error {
	if token == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "[token]"))
}

func latestVersion(ctx context.Context, cfg Config) (string, error) {
	var rel struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := apiGet(ctx, cfg, "/repos/cli/cli/releases/latest", &rel); err != nil {
		return "", err
	}
	v := strings.TrimPrefix(rel.TagName, "v")
	if rel.Draft || rel.Prerelease || !strings.HasPrefix(rel.TagName, "v") || !versionRE.MatchString(v) {
		return "", fmt.Errorf("the newest release of cli/cli has the tag %q, which is not vX.Y.Z of a final release; look at it by hand", clean(rel.TagName))
	}
	return v, nil
}

// clean makes outside text safe for the log: printable, short, one line.
func clean(s string) string {
	return strings.Trim(codeSpan(s), "` ")
}

// download reads url into w, at most max bytes.
func download(ctx context.Context, cfg Config, url string, w io.Writer, max int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := cfg.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("cannot download %s: %w; check the network and try again", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cannot download %s: HTTP %d; look at the release by hand", url, resp.StatusCode)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, max+1))
	if err != nil {
		return fmt.Errorf("cannot download %s: %w", url, err)
	}
	if n > max {
		return fmt.Errorf("%s is larger than %d bytes; look at the release by hand", url, max)
	}
	return nil
}

func releaseFile(cfg Config, version, name string) string {
	return strings.TrimRight(cfg.DownloadURL, "/") + "/cli/cli/releases/download/v" + version + "/" + name
}

// checksums returns the SHA-256 of the two Linux tarballs from
// gh_X.Y.Z_checksums.txt. Each must be there exactly once.
func checksums(ctx context.Context, cfg Config, version string) (map[string]string, error) {
	name := "gh_" + version + "_checksums.txt"
	var buf bytes.Buffer
	if err := download(ctx, cfg, releaseFile(cfg, version, name), &buf, maxChecksum); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, line := range strings.Split(buf.String(), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		for _, a := range arches {
			if f[1] != "gh_"+version+"_linux_"+a+".tar.gz" {
				continue
			}
			if _, dup := out[a]; dup || !sha256RE.MatchString(f[0]) {
				return nil, fmt.Errorf("%s has a bad or second line for linux_%s; look at the release by hand", name, a)
			}
			out[a] = f[0]
		}
	}
	for _, a := range arches {
		if out[a] == "" {
			return nil, fmt.Errorf("%s has no line for linux_%s; look at the release by hand", name, a)
		}
	}
	return out, nil
}

// verifyTarball downloads one tarball, checks its SHA-256 against the
// checksums file, and runs gh attestation verify --repo cli/cli on it.
// The result is a help for the person who moves the pin, so it is a text,
// never a reason to stop.
func verifyTarball(ctx context.Context, cfg Config, version, arch, want string) string {
	if cfg.GhPath == "" {
		return "not run: no gh on the runner"
	}
	dir, err := os.MkdirTemp(cfg.TempDir, "gh-pin-")
	if err != nil {
		return "not run: cannot make a temporary directory"
	}
	defer func() { _ = os.RemoveAll(dir) }()
	name := "gh_" + version + "_linux_" + arch + ".tar.gz"
	path := filepath.Join(dir, name)
	f, err := os.Create(path) //nolint:gosec // G304: the path is in our own temporary directory
	if err != nil {
		return "not run: cannot write the tarball"
	}
	h := sha256.New()
	err = download(ctx, cfg, releaseFile(cfg, version, name), io.MultiWriter(f, h), maxTarball)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "not run: the download failed"
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return "failed: the SHA-256 of the tarball is not the one in the checksums file"
	}
	vctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(vctx, cfg.GhPath, "attestation", "verify", path, "--repo", "cli/cli") //nolint:gosec // G204: gh is the runner's, the path is ours
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.Discard, &stderr
	if err := cmd.Run(); err != nil {
		// The reason goes to the run log only, cleaned and cut; the issue
		// gets only "failed".
		msg := stderr.String()
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		logf(cfg.Out, "gh attestation verify, linux_%s: %v: %s\n", arch, err, clean(msg))
		return "failed"
	}
	return "passed"
}

// advisories returns the published advisories of cli/cli that came out
// after the pinned release, those that name attestation first.
func advisories(ctx context.Context, cfg Config, pinned string) ([]Advisory, error) {
	var rel struct {
		PublishedAt time.Time `json:"published_at"`
	}
	if err := apiGet(ctx, cfg, "/repos/cli/cli/releases/tags/v"+pinned, &rel); err != nil {
		return nil, fmt.Errorf("the date of gh %s: %w", pinned, err)
	}
	if rel.PublishedAt.IsZero() {
		return nil, fmt.Errorf("the release of gh %s has no date", pinned)
	}
	var list []struct {
		GHSA        string    `json:"ghsa_id"`
		Summary     string    `json:"summary"`
		Description string    `json:"description"`
		Severity    string    `json:"severity"`
		PublishedAt time.Time `json:"published_at"`
	}
	q := url.Values{"state": {"published"}, "sort": {"published"}, "direction": {"desc"}, "per_page": {"100"}}
	if err := apiGet(ctx, cfg, "/repos/cli/cli/security-advisories?"+q.Encode(), &list); err != nil {
		return nil, err
	}
	// One page of 100, newest first. If even the last one is newer than
	// the pin, the list may be cut: say so rather than show part of it.
	if len(list) >= 100 && list[len(list)-1].PublishedAt.After(rel.PublishedAt) {
		return nil, errors.New("more than 100 advisories since the pinned release; the list would be cut")
	}
	var out []Advisory
	for _, a := range list {
		if !a.PublishedAt.After(rel.PublishedAt) {
			continue
		}
		if !ghsaRE.MatchString(a.GHSA) {
			return nil, errors.New("an advisory has an ID that is not GHSA-xxxx-xxxx-xxxx")
		}
		sev := strings.ToLower(a.Severity)
		if !severities[sev] {
			sev = "unknown severity"
		}
		out = append(out, Advisory{
			ID:          a.GHSA,
			Severity:    sev,
			Summary:     a.Summary,
			Published:   a.PublishedAt,
			Attestation: strings.Contains(strings.ToLower(a.Summary+" "+a.Description), "attestation"),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Attestation != out[j].Attestation {
			return out[i].Attestation
		}
		return out[i].Published.After(out[j].Published)
	})
	return out, nil
}

type issue struct {
	Number      int                    `json:"number"`
	Title       string                 `json:"title"`
	Body        string                 `json:"body"`
	User        struct{ Login string } `json:"user"`
	PullRequest json.RawMessage        `json:"pull_request"`
}

// upsertIssue opens the issue, or updates the open one that the check
// opened before. An issue that is the same already is left alone.
func upsertIssue(ctx context.Context, cfg Config, r Report) error {
	// All open issues, at most 10 pages of 100. The author is checked
	// below, on each issue.
	var list []issue
	for page := 1; page <= 10; page++ {
		q := url.Values{"state": {"open"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		var part []issue
		if err := apiGet(ctx, cfg, "/repos/"+cfg.Repo+"/issues?"+q.Encode(), &part); err != nil {
			return fmt.Errorf("cannot list the open issues: %w", err)
		}
		list = append(list, part...)
		if len(part) < 100 {
			break
		}
	}
	var found *issue
	for i := range list {
		is := &list[i]
		if len(is.PullRequest) > 0 && string(is.PullRequest) != "null" {
			continue
		}
		if is.User.Login == botLogin && strings.HasPrefix(is.Body, Marker) && strings.HasPrefix(is.Title, TitlePrefix) {
			if found == nil || is.Number < found.Number {
				found = is
			}
		}
	}
	body := map[string]string{"title": r.Title(), "body": r.Body()}
	if found == nil {
		var made issue
		if err := apiDo(ctx, cfg, http.MethodPost, "/repos/"+cfg.Repo+"/issues", body, &made); err != nil {
			return fmt.Errorf("cannot open the issue: %w", err)
		}
		logf(cfg.Out, "Opened issue #%d: %s\n", made.Number, r.Title())
		return nil
	}
	if found.Title == body["title"] && sameText(found.Body, body["body"]) {
		logf(cfg.Out, "Issue #%d says this already. Nothing to do.\n", found.Number)
		return nil
	}
	if err := apiDo(ctx, cfg, http.MethodPatch, "/repos/"+cfg.Repo+"/issues/"+strconv.Itoa(found.Number), body, nil); err != nil {
		return fmt.Errorf("cannot update issue #%d: %w", found.Number, err)
	}
	logf(cfg.Out, "Updated issue #%d: %s\n", found.Number, r.Title())
	return nil
}

// sameText compares two issue bodies. An edit on github.com may store the
// body with CRLF line ends and other spaces at the end.
func sameText(a, b string) bool {
	norm := func(s string) string {
		return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	}
	return norm(a) == norm(b)
}
