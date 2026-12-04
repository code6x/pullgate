package ghdeploy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// The promotion rule (DESIGN.md section 26): a tip T may be asked only
// when the environment From has a deployment of T with task "deploy" and
// a success status (S is the time of the first one), and From has no
// failure and no error status after S. The age of S is checked by the
// caller. Every call is a GET; GitHub's answer text is never logged or
// shown.

// The verdicts of the promotion rule.
const (
	PromoNoSuccess = "no-success" // no success of T in From yet
	PromoFailure   = "failure"    // a failure or an error in From after S
	PromoOK        = "ok"         // a success of T, and nothing failed since
	PromoWait      = "unreachable"
)

// Verdict is what the promotion rule found.
type Verdict struct {
	Kind    string
	Since   time.Time // S: the first success of T in From (PromoOK, PromoFailure)
	Failure time.Time // the newest failure or error after S (PromoFailure)
	// Reason is a fixed text with the HTTP code (PromoWait); never
	// GitHub's text.
	Reason string
	// Refused is set when GitHub refused the token (401, a 403 that is
	// not a rate limit, 404).
	Refused bool
}

// PromoFuture is how far in the future a success on GitHub may be, by
// the clock of root, and still count.
const PromoFuture = 5 * time.Minute

// PromoLookBack is how long before S a deployment of From may be made
// and still have its statuses read for rule 3. pullgate drops a post
// that waits for more than 24 hours (MaxAge).
const PromoLookBack = MaxAge

// promoPage is the number of items in one page. GitHub's deployment and
// status objects are 2 to 5 KiB each (with the creator, and the app of a
// deployment that an Actions job made), so a page stays below the 64 KiB
// that pullgate reads.
const promoPage = 10

// The most pages pullgate reads for one list. More is an answer that
// pullgate cannot read: the tip waits (fail closed).
const (
	promoMaxPagesSHA      = 10
	promoMaxPagesEnv      = 50
	promoMaxPagesStatuses = 10
)

// PromoTimeout is the most time of all the calls of one check.
const PromoTimeout = 30 * time.Second

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

type remoteDeployment struct {
	ID          int64     `json:"id"`
	SHA         string    `json:"sha"`
	Task        string    `json:"task"`
	Environment string    `json:"environment"`
	CreatedAt   time.Time `json:"created_at"`
}

type remoteStatus struct {
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
}

// errPromo is a call that gave no list that pullgate can use.
type errPromo struct {
	reason  string
	refused bool
}

func (e *errPromo) Error() string { return e.reason }

// getList makes one GET and decodes a JSON list into out. The url never
// comes from GitHub: pages are counted by pullgate, the Link header is
// never followed.
func (c *Client) getList(ctx context.Context, path string, q url.Values, out any) *errPromo {
	cctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	code, hdr, ans, err := c.do(cctx, http.MethodGet, c.repoURL()+path+"?"+q.Encode(), nil)
	switch {
	case err != nil && code == 0:
		return &errPromo{reason: "no answer from GitHub (a network error, a TLS error or a timeout)"}
	case err != nil:
		return &errPromo{reason: fmt.Sprintf("HTTP %d: the answer was cut off", code)}
	case code == http.StatusOK:
	case code >= 300 && code < 400:
		return &errPromo{reason: fmt.Sprintf("HTTP %d: a redirect, which pullgate never follows. Fix: set repository in [github] to the repo's name now", code)}
	case code >= 500 && code <= 599:
		return &errPromo{reason: fmt.Sprintf("HTTP %d: an error of GitHub", code)}
	case code == http.StatusTooManyRequests:
		return &errPromo{reason: "HTTP 429: the rate limit of GitHub"}
	case code == http.StatusForbidden && rateLimited(hdr, ans):
		return &errPromo{reason: "HTTP 403: the rate limit of GitHub"}
	case code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusNotFound:
		return &errPromo{reason: fmt.Sprintf("HTTP %d: the token is refused, or cannot see the repo", code), refused: true}
	default:
		return &errPromo{reason: fmt.Sprintf("HTTP %d: an answer that pullgate does not take", code)}
	}
	if ans == nil {
		return &errPromo{reason: "HTTP 200: the answer is larger than 64 KiB"}
	}
	if json.Unmarshal(ans, out) != nil {
		return &errPromo{reason: "HTTP 200: an answer that pullgate cannot read"}
	}
	return nil
}

// deployments reads the pages of GET /deployments with q, newest first,
// until a page is not full, stop says so, or max pages (an error).
func (c *Client) deployments(ctx context.Context, q url.Values, maxPages int, stop func([]remoteDeployment) bool) ([]remoteDeployment, *errPromo) {
	var all []remoteDeployment
	for page := 1; ; page++ {
		if page > maxPages {
			return nil, &errPromo{reason: "more deployments than pullgate reads (" + strconv.Itoa(maxPages*promoPage) + ")"}
		}
		q.Set("per_page", strconv.Itoa(promoPage))
		q.Set("page", strconv.Itoa(page))
		var ds []remoteDeployment
		if e := c.getList(ctx, "/deployments", q, &ds); e != nil {
			return nil, e
		}
		if len(ds) > promoPage {
			return nil, &errPromo{reason: "HTTP 200: a page with more deployments than asked for"}
		}
		for _, d := range ds {
			if d.ID <= 0 || !shaRE.MatchString(d.SHA) || d.CreatedAt.IsZero() {
				return nil, &errPromo{reason: "HTTP 200: a deployment that pullgate cannot read"}
			}
		}
		for _, d := range ds {
			// Newest first, as GitHub lists them: else the early stop
			// could miss a newer failure.
			if len(all) > 0 && d.CreatedAt.After(all[len(all)-1].CreatedAt) {
				return nil, &errPromo{reason: "HTTP 200: deployments that are not newest first"}
			}
			all = append(all, d)
		}
		if len(ds) < promoPage || (stop != nil && stop(ds)) {
			return all, nil
		}
	}
}

// statuses reads all statuses of the deployment id.
func (c *Client) statuses(ctx context.Context, id int64) ([]remoteStatus, *errPromo) {
	var all []remoteStatus
	for page := 1; ; page++ {
		if page > promoMaxPagesStatuses {
			return nil, &errPromo{reason: "more statuses than pullgate reads (" + strconv.Itoa(promoMaxPagesStatuses*promoPage) + ")"}
		}
		q := url.Values{"per_page": {strconv.Itoa(promoPage)}, "page": {strconv.Itoa(page)}}
		var ss []remoteStatus
		if e := c.getList(ctx, "/deployments/"+strconv.FormatInt(id, 10)+"/statuses", q, &ss); e != nil {
			return nil, e
		}
		if len(ss) > promoPage {
			return nil, &errPromo{reason: "HTTP 200: a page with more statuses than asked for"}
		}
		for _, s := range ss {
			if s.State == "" || s.CreatedAt.IsZero() {
				return nil, &errPromo{reason: "HTTP 200: a status that pullgate cannot read"}
			}
		}
		all = append(all, ss...)
		if len(ss) < promoPage {
			return all, nil
		}
	}
}

// Promotion checks rules 1 and 3 of the promotion rule for sha in the
// environment from, by the clock now. Every problem is PromoWait.
func (c *Client) Promotion(ctx context.Context, from, sha string, now time.Time) Verdict {
	ctx, cancel := context.WithTimeout(ctx, PromoTimeout)
	defer cancel()
	wait := func(e *errPromo) Verdict { return Verdict{Kind: PromoWait, Reason: e.reason, Refused: e.refused} }
	if !shaRE.MatchString(sha) {
		return Verdict{Kind: PromoWait, Reason: "not a full SHA"}
	}
	// Rule 1: the first success of a deployment of sha, task deploy.
	ds, e := c.deployments(ctx, url.Values{"sha": {sha}, "environment": {from}, "task": {"deploy"}}, promoMaxPagesSHA, nil)
	if e != nil {
		return wait(e)
	}
	read := map[int64][]remoteStatus{}
	var since time.Time
	for _, d := range ds {
		// The filters of the call are checked again: a status of
		// another commit, task or environment never counts.
		if d.SHA != sha || d.Task != "deploy" || d.Environment != from {
			continue
		}
		ss, e := c.statuses(ctx, d.ID)
		if e != nil {
			return wait(e)
		}
		read[d.ID] = ss
		for _, s := range ss {
			if s.State != Success || s.CreatedAt.After(now.Add(PromoFuture)) {
				continue
			}
			if since.IsZero() || s.CreatedAt.Before(since) {
				since = s.CreatedAt
			}
		}
	}
	if since.IsZero() {
		return Verdict{Kind: PromoNoSuccess}
	}
	// Rule 3: no failure and no error in From after S, of any
	// deployment. Newest first, back to PromoLookBack before S.
	cutoff := since.Add(-PromoLookBack)
	all, e := c.deployments(ctx, url.Values{"environment": {from}}, promoMaxPagesEnv, func(page []remoteDeployment) bool {
		return page[len(page)-1].CreatedAt.Before(cutoff)
	})
	if e != nil {
		return wait(e)
	}
	// The list must hold each deployment of rule 1 in its time: an answer
	// that leaves one out is not a list of the environment.
	listed := map[int64]bool{}
	for _, d := range all {
		listed[d.ID] = true
	}
	for _, d := range ds {
		if d.SHA == sha && d.Task == "deploy" && d.Environment == from && !d.CreatedAt.Before(cutoff) && !listed[d.ID] {
			return Verdict{Kind: PromoWait, Reason: "HTTP 200: the list of the environment does not hold the deployment of the commit"}
		}
	}
	v := Verdict{Kind: PromoOK, Since: since}
	for _, d := range all {
		if d.Environment != from || d.CreatedAt.Before(cutoff) {
			continue
		}
		ss, ok := read[d.ID]
		if !ok {
			if ss, e = c.statuses(ctx, d.ID); e != nil {
				return wait(e)
			}
			read[d.ID] = ss
		}
		for _, s := range ss {
			if (s.State == Failure || s.State == Error) && s.CreatedAt.After(since) && s.CreatedAt.After(v.Failure) {
				v.Kind, v.Failure = PromoFailure, s.CreatedAt
			}
		}
	}
	return v
}
