//go:build linux

// Package sinkhttp is the plugin sink-http (DESIGN.md section 28): an
// HTTPS POST of each event in CloudEvents structured mode, signed with
// HMAC-SHA256, so the receiver can check the sender.
package sinkhttp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/sink"
)

// Version is set by cmd/pullgate: the version of pullgate.
var Version = "dev"

// SignatureHeader carries "sha256=" and the hex HMAC-SHA256 of the body,
// made with the secret of secret_file.
const SignatureHeader = "X-Pullgate-Signature-256"

// ContentType is CloudEvents structured mode.
const ContentType = "application/cloudevents+json; charset=utf-8"

// CallTimeout is the most time of one POST.
const CallTimeout = 20 * time.Second

// MinSecret is the shortest secret.
const MinSecret = 16

// Settings are the settings of a sink-http [[sink]].
type Settings struct {
	URL string `json:"url"`
}

// Impl is sink-http.
type Impl struct {
	// HTTP is the client; nil is the default (tests give none: the
	// receiver is on 127.0.0.1 over http).
	HTTP *http.Client
}

var _ sink.Impl = (*Impl)(nil)

// Describe answers describe.
func (i *Impl) Describe() plugin.Description {
	return plugin.Description{
		ID: sink.HTTP, Version: Version, Contract: sink.Type, ContractVersion: sink.ContractVersion,
		Operations: []string{plugin.Describe, sink.OpPublish, sink.OpCheck}, Can: []string{sink.CanEvent},
	}
}

func (i *Impl) settings(raw json.RawMessage) (Settings, error) {
	var s Settings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("the settings of the [[sink]]: %s. Fix: set only url", plugin.CleanReason(err.Error()))
	}
	if s.URL == "" {
		return s, fmt.Errorf("the settings have no url. Fix: set settings = { url = \"https://hooks.example.com/pullgate\" }")
	}
	if err := config.CheckAPIURL(s.URL, "an https:// url"); err != nil {
		// Not the url itself: its path may hold a secret.
		return s, errors.New("settings url must be an https:// url (or http://127.0.0.1:PORT for a test), with no user info, query or fragment. Fix: correct url in the [[sink]] settings")
	}
	return s, nil
}

func secret(path string) (string, error) {
	s, err := sink.ReadSecret(path)
	if err != nil {
		return "", err
	}
	if len(s) < MinSecret {
		return "", fmt.Errorf("the secret in %s is shorter than %d characters. Fix: write a random secret, for example: openssl rand -hex 32", path, MinSecret)
	}
	return s, nil
}

// Check checks the settings and the secret file. It sends nothing.
func (i *Impl) Check(_ context.Context, in sink.CheckIn) sink.CheckOut {
	if _, err := i.settings(in.Settings); err != nil {
		return sink.CheckOut{Reason: err.Error()}
	}
	if _, err := secret(in.SecretFile); err != nil {
		return sink.CheckOut{Reason: err.Error()}
	}
	return sink.CheckOut{OK: true}
}

// Sign is the value of SignatureHeader for body.
func Sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func (i *Impl) client() *http.Client {
	if i.HTTP != nil {
		return i.HTTP
	}
	return &http.Client{
		Timeout: CallTimeout,
		Transport: &http.Transport{
			Proxy:                 nil,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			DialContext:           (&net.Dialer{Timeout: CallTimeout}).DialContext,
			TLSHandshakeTimeout:   CallTimeout,
			ResponseHeaderTimeout: CallTimeout,
			DisableKeepAlives:     true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Publish POSTs the event. 2xx is accepted; no answer, 408, 425, 429 and
// 5xx are retry; any other answer (a redirect too) is rejected.
func (i *Impl) Publish(ctx context.Context, in sink.PublishIn) sink.PublishOut {
	s, err := i.settings(in.Settings)
	if err != nil {
		return sink.PublishOut{Result: sink.Rejected, Reason: err.Error()}
	}
	key, err := secret(in.SecretFile)
	if err != nil {
		// The owner can fix the file; the event waits.
		return sink.PublishOut{Result: sink.Retry, Reason: err.Error()}
	}
	body, err := json.Marshal(in.Event)
	if err != nil {
		return sink.PublishOut{Result: sink.Rejected, Reason: "the event cannot be written as JSON"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return sink.PublishOut{Result: sink.Rejected, Reason: "settings url: the request cannot be made"}
	}
	req.Header.Set("Content-Type", ContentType)
	req.Header.Set("User-Agent", "pullgate-sink-http/"+Version)
	req.Header.Set(SignatureHeader, Sign(key, body))
	resp, err := i.client().Do(req)
	if err != nil {
		// Not the error text: it may quote the url.
		return sink.PublishOut{Result: sink.Retry, Reason: "no answer from the receiver (network, TLS or timeout)"}
	}
	// The answer is the status code: the body is not read, so a receiver
	// that stalls it cannot hold an accepted event.
	_ = resp.Body.Close()
	code := resp.StatusCode
	switch {
	case code >= 200 && code < 300:
		return sink.PublishOut{Result: sink.Accepted}
	case code == http.StatusRequestTimeout || code == http.StatusTooEarly || code == http.StatusTooManyRequests || code >= 500:
		return sink.PublishOut{Result: sink.Retry, Reason: fmt.Sprintf("the receiver answered HTTP %d", code)}
	case code >= 300 && code < 400:
		return sink.PublishOut{Result: sink.Rejected, Reason: fmt.Sprintf("the receiver answered HTTP %d (a redirect is never followed). Fix: set url to the final address", code)}
	}
	return sink.PublishOut{Result: sink.Rejected, Reason: fmt.Sprintf("the receiver answered HTTP %d", code)}
}
