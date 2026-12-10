// Package promo reads the GitHub deployments of another environment for
// the promotion rule (DESIGN.md section 26), for the operation promotion
// of sink-github. Every call is a GET. It runs in the sink plugin, as the
// sink's user, never in root's run (code6x/pullgate#131).
package promo

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"time"
)

// maxAnswer is the most bytes of a GitHub answer that are read.
const maxAnswer = 64 << 10

// CallTimeout is the longest wait for one call.
const CallTimeout = 5 * time.Second

// MaxAge is how long before the first success a deployment of the other
// environment may be made and still count (PromoLookBack): the 24 hours
// that sink-github tries a post.
const MaxAge = 24 * time.Hour

// NewHTTPClient is the HTTP client of the reads: TLS 1.2 or newer, no
// proxy, no redirect. roots nil is the system roots (tests give their own).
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

// Client reads the GitHub API for one instance. Token is never printed,
// logged or returned in an error.
type Client struct {
	API         string // without a slash at the end
	Repository  string // owner/repo
	Environment string
	Token       string
	HTTP        *http.Client
}

func (c *Client) repoURL() string { return c.API + "/repos/" + c.Repository }

// RefusedText is the alert when GitHub refuses the token.
func RefusedText(repo string) string {
	return "GitHub refused the token of sink-github: make a new one for " + repo + " with Deployments: read and write"
}

func rateLimited(hdr http.Header, ans []byte) bool {
	return hdr.Get("X-Ratelimit-Remaining") == "0" || hdr.Get("Retry-After") != "" || bytes.Contains(bytes.ToLower(ans), []byte("rate limit"))
}

var errBody = errors.New("the answer was cut off")

// do makes one call. The answer is read up to maxAnswer bytes; a larger
// one comes back as nil. A read error comes back with the code and
// errBody. The error never holds the token or the url.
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

// The states of a GitHub deployment status that the rule reads.
const (
	Success = "success"
	Failure = "failure"
	Error   = "error"
)
