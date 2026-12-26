//go:build linux

// Package sinkgithub is the plugin sink-github (DESIGN.md section 22): it
// records each apply, rollback, hold, broken state and cut-off of an
// instance as a GitHub deployment with deployment statuses. It runs
// outside the instance lock, as the sink's user, from pullgate deliver.
package sinkgithub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/sink"
)

// Version is set by cmd/pullgate: the version of pullgate.
var Version = "dev"

// The states of a deployment status.
const (
	InProgress = "in_progress"
	Success    = "success"
	Failure    = "failure"
	Error      = "error"
)

// The roles of a deployment.
const (
	RoleApply    = "apply"
	RoleRollback = "rollback"
)

// The descriptions: fixed text of at most 140 characters, never output of
// a command, never a host name. With summary = true, withSummary adds to it.
const (
	DescApplyStarted     = "the apply started"
	DescApplied          = "applied: the apply and the health check passed"
	DescFixedForward     = "applied: the fix forward passed; the instance is no longer broken"
	DescRollbackStarts   = "failed: the rollback to the commit before starts"
	DescRollbackStarted  = "the rollback to this commit started"
	DescRolledBack       = "rolled back: this commit is live again"
	DescBroken           = "broken: the rollback failed; the host may be in a half state"
	DescHeld             = "held: the host may be in a half state"
	DescFixForwardFailed = "broken: the fix forward failed"
	DescCutOff           = "cut off: check the host"
)

// Descriptions are all descriptions (a test checks their length).
var Descriptions = []string{DescApplyStarted, DescApplied, DescFixedForward, DescRollbackStarts, DescRollbackStarted, DescRolledBack, DescBroken, DescHeld, DescFixForwardFailed, DescCutOff}

// ID is the plugin ID of sink-github.
const ID = sink.GitHub

// CallTimeout is the longest wait for one call.
const CallTimeout = 5 * time.Second

// maxAnswer is the most bytes of a GitHub answer that are read.
const maxAnswer = 64 << 10

// Settings are the settings of a sink-github [[sink]]: the keys of the
// old [github] block, but token_file (secret_file of the [[sink]]).
type Settings struct {
	Repository  string `json:"repository"`
	Environment string `json:"environment"`
	APIURL      string `json:"api_url,omitempty"`
}

var ghRepoRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)

// API is the url of the API, without a slash at the end.
func (s Settings) API() string {
	if s.APIURL == "" {
		return config.DefaultGitHubAPI
	}
	return strings.TrimSuffix(s.APIURL, "/")
}

// ParseSettings checks the settings of a sink-github [[sink]].
func ParseSettings(raw json.RawMessage) (Settings, error) { return parseSettings(raw) }

func parseSettings(raw json.RawMessage) (Settings, error) {
	var s Settings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("the settings of the sink: %s. Fix: set repository, environment and, for GitHub Enterprise, api_url", plugin.CleanReason(err.Error()))
	}
	switch {
	case !ghRepoRE.MatchString(s.Repository) || strings.HasSuffix(s.Repository, ".git") || strings.Trim(s.Repository[strings.Index(s.Repository, "/")+1:], ".") == "":
		return s, errors.New("settings repository is not OWNER/REPO. Fix: write it like \"owner/config-repo\", without .git")
	case !config.ValidName(s.Environment):
		return s, errors.New("settings environment is missing or not a valid name. Fix: use [a-z0-9][a-z0-9-]{0,31}, one name for each host")
	}
	if err := config.CheckAPIURL(s.API(), config.DefaultGitHubAPI); err != nil {
		return s, errors.New("settings api_url must be an https:// url (or http://127.0.0.1:PORT for a test), with no user info, query or fragment")
	}
	return s, nil
}

// CheckRootSecret is the check of a token file that root reads (the old
// [github] block, DESIGN.md section 22): owned by uid (root), mode 0600,
// not a link, and in folders that only root can write, as before.
func CheckRootSecret(path string, uid uint32) error {
	if path == "" || !filepath.IsAbs(path) {
		return errors.New("the token file must be an absolute path. Fix: set secret_file (token_file of [github]) to a path like /etc/pullgate/NAME.github-token")
	}
	if err := safedir.CheckParents(filepath.Dir(path), uid); err != nil {
		return fmt.Errorf("the token file %s: %w. Fix: keep it in a folder that only root can write, like /etc/pullgate", path, err)
	}
	if err := safedir.CheckFile(path, uid, true); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("the token file %s is missing. Fix: write the token there, owned by root, mode 0600", path)
		}
		return fmt.Errorf("the token file: %w", err)
	}
	return nil
}

// tag names the repo, the API and the environment of a remote id, so an
// id is never sent to another repo or server after the settings change.
func (s Settings) tag() string {
	h := sha256.Sum256([]byte(s.API() + "\n" + strings.ToLower(s.Repository) + "\n" + s.Environment))
	return hex.EncodeToString(h[:8])
}

// NewHTTPClient is the HTTP client of the posts: TLS 1.2 or newer, no
// proxy, no redirect, no idle connection. roots nil is the system roots.
func NewHTTPClient(roots *x509.CertPool) *http.Client {
	return &http.Client{
		Timeout: CallTimeout,
		Transport: &http.Transport{
			Proxy:                  nil,
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
			DialContext:            (&net.Dialer{Timeout: CallTimeout}).DialContext,
			TLSHandshakeTimeout:    CallTimeout,
			ResponseHeaderTimeout:  CallTimeout,
			MaxResponseHeaderBytes: 64 << 10,
			// No idle connections: the transport logs bytes that come on
			// an idle one, and those could echo the token.
			DisableKeepAlives: true,
		},
		// A renamed repo answers with a redirect: never follow it.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Client talks to the GitHub API. Token is never printed, logged or
// returned in an error.
type Client struct {
	S     Settings
	Token string
	HTTP  *http.Client
}

// Kind says what to do after a call.
type Kind int

// The kinds of answer.
const (
	Sent  Kind = iota // 201
	Again             // try again later
	Drop              // never again
)

// Answer is what one call gave.
type Answer struct {
	Kind    Kind
	Code    int    // the HTTP code; 0 when no answer came
	ID      int64  // the deployment id of a create
	Reason  string // the HTTP code and a fixed reason, never GitHub's text
	Refused bool   // the token is refused (401, 403 that is not a rate limit, 404 on a create)
}

type createBody struct {
	Ref                   string   `json:"ref"`
	Task                  string   `json:"task"`
	AutoMerge             bool     `json:"auto_merge"`
	RequiredContexts      []string `json:"required_contexts"`
	Environment           string   `json:"environment"`
	ProductionEnvironment bool     `json:"production_environment"`
	TransientEnvironment  bool     `json:"transient_environment"`
	Description           string   `json:"description"`
}

type statusBody struct {
	State       string `json:"state"`
	Description string `json:"description"`
}

func (c *Client) repoURL() string { return c.S.API() + "/repos/" + c.S.Repository }

// Create creates a deployment of sha. approver is a checked approver
// name, or "".
func (c *Client) Create(ctx context.Context, sha, role, approver string) Answer {
	desc := "pullgate " + role
	if approver != "" {
		desc += ", approved by " + approver
	}
	return c.post(ctx, true, c.repoURL()+"/deployments", createBody{
		Ref: sha, Task: "deploy", AutoMerge: false, RequiredContexts: []string{},
		Environment: c.S.Environment, Description: desc,
	})
}

// approverOf is the approver name of an apply_started event, or "". A
// name that is not of the form of listener.toml is left out of a
// description, never sent.
func approverOf(d sink.Data) string {
	if d.Event != sink.ApplyStarted || !config.ValidName(d.Approver) {
		return ""
	}
	return d.Approver
}

// MaxDescription is the most characters that GitHub takes in the
// description of a status.
const MaxDescription = 140

// markRE keeps the characters of a name that GitHub could turn into a
// mention or a link to an issue or a page out of a description.
var markRE = regexp.MustCompile(`[@#]|://`)

// withSummary adds the summary of the apply to the description of its last
// status: the counts, and of the names only those of the failed steps that
// fit. It is desc alone when the event has no summary, or not a good one.
func withSummary(desc string, d sink.Data) string {
	s := d.Summary
	if s == nil || s.Check() != nil || (d.Event != sink.Applied && d.Event != sink.Failed && d.Event != sink.Broken) {
		return desc
	}
	out := desc + "; " + s.Counts()
	if utf8.RuneCountInString(out) > MaxDescription {
		return desc
	}
	if len(s.FailedSteps) == 0 {
		return out
	}
	names := []rune(out + ": " + markRE.ReplaceAllString(strings.Join(s.FailedSteps, ", "), "_"))
	if len(names) > MaxDescription {
		names = append(names[:MaxDescription-1], '…')
	}
	return string(names)
}

// Status posts a status on the deployment id.
func (c *Client) Status(ctx context.Context, id int64, state, desc string) Answer {
	return c.post(ctx, false, c.repoURL()+"/deployments/"+strconv.FormatInt(id, 10)+"/statuses", statusBody{State: state, Description: desc})
}

func (c *Client) post(ctx context.Context, create bool, url string, body any) Answer {
	b, err := json.Marshal(body)
	if err != nil {
		return Answer{Kind: Drop, Reason: "the post could not be made"}
	}
	cctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	code, hdr, ans, err := c.do(cctx, http.MethodPost, url, b)
	if errors.Is(err, errBody) && code == http.StatusCreated && create {
		return Answer{Kind: Again, Code: code, Reason: "HTTP 201: the answer was cut off (a network error or a timeout)"}
	}
	if err != nil && code == 0 {
		return Answer{Kind: Again, Reason: "no answer from GitHub (a network error, a TLS error or a timeout)"}
	}
	a := Answer{Code: code}
	switch {
	case code == http.StatusCreated && !create:
		a.Kind = Sent
	case code == http.StatusCreated:
		var r struct {
			ID int64 `json:"id"`
		}
		if ans == nil || json.Unmarshal(ans, &r) != nil || r.ID <= 0 {
			a.Kind, a.Reason = Drop, "HTTP 201: the answer has no deployment id, or is too large"
			break
		}
		a.Kind, a.ID = Sent, r.ID
	case code >= 300 && code < 400:
		a.Kind, a.Reason = Drop, fmt.Sprintf("HTTP %d: the repo moved. Fix: set repository to its new name", code)
	case code >= 500 && code <= 599:
		a.Kind, a.Reason = Again, fmt.Sprintf("HTTP %d: an error of GitHub", code)
	case code == http.StatusTooManyRequests:
		a.Kind, a.Reason = Again, "HTTP 429: the rate limit of GitHub"
	case code == http.StatusForbidden && (hdr.Get("X-Ratelimit-Remaining") == "0" || hdr.Get("Retry-After") != "" || bytes.Contains(bytes.ToLower(ans), []byte("rate limit"))):
		a.Kind, a.Reason = Again, "HTTP 403: the rate limit of GitHub"
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		a.Kind, a.Reason, a.Refused = Again, fmt.Sprintf("HTTP %d: the token is refused", code), true
	case code == http.StatusNotFound && create:
		a.Kind, a.Reason, a.Refused = Again, "HTTP 404: the repo is not found with this token", true
	case code == http.StatusNotFound:
		a.Kind, a.Reason = Drop, "HTTP 404: the deployment is not on GitHub any more"
	case code == http.StatusConflict || code == http.StatusUnprocessableEntity:
		a.Kind, a.Reason = Drop, fmt.Sprintf("HTTP %d: GitHub did not take the post (for example, the commit is not on GitHub)", code)
	default:
		a.Kind, a.Reason = Drop, fmt.Sprintf("HTTP %d: an answer that pullgate does not take", code)
	}
	return a
}

// Get calls GET path of the repo (check) and returns the HTTP code.
func (c *Client) Get(ctx context.Context, path string) (int, error) {
	cctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	code, _, _, err := c.do(cctx, http.MethodGet, c.repoURL()+path, nil)
	if err != nil && code == 0 {
		return 0, errors.New("no answer from GitHub (a network error, a TLS error or a timeout)")
	}
	return code, nil
}

// errBody is a network error while the answer was read.
var errBody = errors.New("the answer was cut off")

// do makes one call. The answer is read up to maxAnswer bytes; a larger
// one comes back as nil. The error never holds the token or the url.
func (c *Client) do(ctx context.Context, method, url string, body []byte) (int, http.Header, []byte, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return 0, nil, nil, errors.New("bad request")
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "pullgate")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	h := c.HTTP
	if h == nil {
		h = NewHTTPClient(nil)
	}
	resp, err := h.Do(req)
	if err != nil {
		return 0, nil, nil, errors.New("no answer")
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, errBody
	}
	if len(b) > maxAnswer {
		b = nil
	}
	return resp.StatusCode, resp.Header, b, nil
}

// RefusedText is the fixed text of the token-refused notice.
func RefusedText(instance, repo string) string {
	return "the GitHub token of instance " + instance + " is refused: make a new one for " + repo + " with Deployments: read and write"
}

// step is what one event posts.
type step struct {
	role, state, desc string
}

// stepOf maps an event to its posts (the table of DESIGN.md section 22).
// ok is false for an event that posts nothing.
func stepOf(d sink.Data) (step, bool) {
	switch d.Event {
	case sink.ApplyStarted:
		return step{RoleApply, InProgress, DescApplyStarted}, true
	case sink.RollbackStarted:
		return step{RoleRollback, InProgress, DescRollbackStarted}, true
	case sink.Applied:
		if d.Outcome == sink.OutcomeFixForward {
			return step{RoleApply, Success, DescFixedForward}, true
		}
		return step{RoleApply, Success, DescApplied}, true
	case sink.Failed:
		switch d.Outcome {
		case sink.OutcomeRollingBack:
			return step{RoleApply, Failure, DescRollbackStarts}, true
		case sink.OutcomeHeld:
			return step{RoleApply, Failure, DescHeld}, true
		}
		return step{}, false // a failed fix forward: broken follows
	case sink.RolledBack:
		return step{RoleRollback, Success, DescRolledBack}, true
	case sink.Broken:
		if d.Outcome == sink.OutcomeFixForward {
			return step{RoleApply, Error, DescFixForwardFailed}, true
		}
		return step{RoleRollback, Error, DescBroken}, true
	case sink.CutOff:
		return step{RoleApply, Error, DescCutOff}, true
	}
	return step{}, false
}

// Impl is sink-github.
type Impl struct {
	HTTP *http.Client // nil is NewHTTPClient(nil)
}

var _ sink.Impl = (*Impl)(nil)

// Describe answers describe.
func (i *Impl) Describe() plugin.Description {
	return plugin.Description{
		ID: ID, Version: Version, Contract: sink.Type, ContractVersion: sink.ContractVersion,
		Operations: []string{plugin.Describe, sink.OpPublish, sink.OpCheck, sink.OpPromotion}, Can: []string{sink.CanDeployment, sink.CanPromotion},
	}
}

func (i *Impl) client(raw json.RawMessage, secret string) (*Client, error) {
	s, err := parseSettings(raw)
	if err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		if err := CheckRootSecret(secret, 0); err != nil {
			return nil, err
		}
	}
	tok, err := sink.ReadSecret(secret)
	if err != nil {
		return nil, err
	}
	return &Client{S: s, Token: tok, HTTP: i.HTTP}, nil
}

// The remote id is "ID@TAG" or "ID@TAG/STATE": the deployment id, the
// tag of the settings, and the state of the last status that GitHub took.
// So a status that was taken is not posted twice (an event sent again
// after a stop), and an id never goes to another repo or server.
func remoteOf(id int64, s Settings, state string) string {
	r := strconv.FormatInt(id, 10) + "@" + s.tag()
	if state != "" {
		r += "/" + state
	}
	return r
}

var remoteRE = regexp.MustCompile(`^([1-9][0-9]{0,18})@([0-9a-f]{16})(?:/(in_progress|success|failure|error))?$`)

// StepOf is the status that an event posts, and false for an event that
// posts nothing (the table of DESIGN.md section 22).
func StepOf(d sink.Data) (state, desc string, ok bool) {
	st, ok := stepOf(d)
	return st.state, st.desc, ok
}

// Publish posts what the event needs. A status event whose deployment is
// not known yet (its create was lost or refused) creates it first. Within
// one deployment each state comes once, so the state in the remote id
// tells a status that GitHub has taken already.
func (i *Impl) Publish(ctx context.Context, in sink.PublishIn) sink.PublishOut {
	st, ok := stepOf(in.Event.Data)
	if !ok {
		return sink.PublishOut{Result: sink.Accepted, RemoteID: in.RemoteID}
	}
	if _, err := parseSettings(in.Settings); err != nil {
		return sink.PublishOut{Result: sink.Rejected, Reason: err.Error()}
	}
	c, err := i.client(in.Settings, in.SecretFile)
	if err != nil {
		return sink.PublishOut{Result: sink.Retry, Reason: err.Error(), RemoteID: in.RemoteID}
	}
	d := in.Event.Data
	var id int64
	if in.RemoteID != "" {
		m := remoteRE.FindStringSubmatch(in.RemoteID)
		if m == nil {
			return sink.PublishOut{Result: sink.Rejected, Reason: "the remote id of the deployment is not one of sink-github"}
		}
		if m[2] != c.S.tag() {
			return sink.PublishOut{Result: sink.Rejected, Reason: "the settings changed since the deployment was made; its statuses are not sent to another repo or server"}
		}
		id, _ = strconv.ParseInt(m[1], 10, 64)
		if m[3] == st.state {
			return sink.PublishOut{Result: sink.Accepted, RemoteID: in.RemoteID} // taken before
		}
	}
	fail := func(a Answer, remote string) sink.PublishOut {
		out := sink.PublishOut{Result: sink.Rejected, Reason: a.Reason, RemoteID: remote}
		if a.Kind == Again {
			out.Result = sink.Retry
		}
		if a.Refused {
			out.Alert = RefusedText(d.Instance, c.S.Repository)
		}
		return out
	}
	if id == 0 {
		if !shaRE.MatchString(d.SHA) {
			return sink.PublishOut{Result: sink.Rejected, Reason: "the event has no commit to make a deployment of"}
		}
		a := c.Create(ctx, d.SHA, st.role, approverOf(d))
		if a.Kind != Sent {
			return fail(a, "")
		}
		id = a.ID
	}
	desc := st.desc
	if who := approverOf(d); who != "" {
		desc += ", approved by " + who
	}
	full := withSummary(desc, d)
	a := c.Status(ctx, id, st.state, full)
	if a.Code == http.StatusUnprocessableEntity && full != desc {
		// GitHub does not take the text: the status counts more than the
		// summary, so it goes out with the fixed text.
		a = c.Status(ctx, id, st.state, desc)
	}
	if a.Kind != Sent {
		return fail(a, remoteOf(id, c.S, ""))
	}
	return sink.PublishOut{Result: sink.Accepted, RemoteID: remoteOf(id, c.S, st.state)}
}

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// Check reads the repo and one deployment with the token: GET only. It
// writes nothing to GitHub.
func (i *Impl) Check(ctx context.Context, in sink.CheckIn) sink.CheckOut {
	c, err := i.client(in.Settings, in.SecretFile)
	if err != nil {
		return sink.CheckOut{Reason: err.Error()}
	}
	for _, p := range []string{"", "/deployments?per_page=1"} {
		code, err := c.Get(ctx, p)
		what := "GET /repos/" + c.S.Repository + p
		switch {
		case err != nil:
			return sink.CheckOut{Reason: what + ": " + err.Error() + ". Fix: check the network of the host and api_url"}
		case code == http.StatusOK:
		case code >= 300 && code < 400:
			return sink.CheckOut{Reason: fmt.Sprintf("%s: HTTP %d: the repo moved. Fix: set repository to its new name", what, code)}
		case code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusNotFound:
			return sink.CheckOut{Reason: fmt.Sprintf("%s: HTTP %d: the token is refused, or cannot see the repo. Fix: make a new fine-grained token for %s with Deployments: read and write, and write it to %s", what, code, c.S.Repository, in.SecretFile)}
		default:
			return sink.CheckOut{Reason: fmt.Sprintf("%s: HTTP %d. Fix: check api_url, then try again", what, code)}
		}
	}
	return sink.CheckOut{OK: true, Reason: "the token can read the repo and its deployments. Write access is checked only by the first post"}
}
