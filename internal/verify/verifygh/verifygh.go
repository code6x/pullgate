//go:build linux

// Package verifygh is the verifier plugin code6x.pullgate/verify-gh
// (DESIGN.md section 29): it checks a Sigstore bundle of a GitHub
// Actions build with "gh attestation verify", and answers the claims of
// the signed certificate and statement. The caller checks the claims
// again (verify.Check).
package verifygh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/verify"
)

// Version is the version that describe reports (the pullgate version).
var Version = "dev"

// MinGH is the oldest gh that may check an attestation.
const MinGH = "2.93.0"

// DefaultGH is the path of gh when the settings name none.
const DefaultGH = "/usr/bin/gh"

// maxOutput is the most output of gh that is read.
const maxOutput = 4 << 20

// Settings are the settings of verify-gh in the host config.
type Settings struct {
	// GH is the absolute path of gh. It must be a file that only the
	// plugin's user (or root) can change, in safe folders.
	GH string `json:"gh,omitempty"`
}

// Impl is verify-gh.
type Impl struct {
	// OwnGroup runs gh in its own process group, killed at the time
	// limit: for verify-gh in root's own process (verify.Local). Through
	// the catalog it is false: gh stays in the plugin's process group,
	// which the catalog kills at its time limit.
	OwnGroup bool
}

var _ verify.Impl = (*Impl)(nil)

// Describe answers describe.
func (*Impl) Describe() plugin.Description {
	return plugin.Description{
		ID: verify.GH, Version: Version, Contract: verify.Type, ContractVersion: verify.ContractVersion,
		Operations: []string{plugin.Describe, verify.OpVerify}, Can: []string{verify.ProfileGitHub},
	}
}

func refuse(f string, a ...any) verify.Out {
	return verify.Out{Reason: plugin.CleanReason(fmt.Sprintf(f, a...))}
}

// Verify runs gh attestation verify and reads the claims of the result
// that names the file with its SHA-256.
func (i *Impl) Verify(ctx context.Context, in verify.In) verify.Out {
	if in.Policy.Profile != verify.ProfileGitHub {
		return refuse("verify-gh checks only the profile %s, not %q; use another verifier", verify.ProfileGitHub, in.Policy.Profile)
	}
	p, err := in.Policy.Normal()
	if err != nil {
		return refuse("%v", err)
	}
	s, err := settings(in.Settings)
	if err != nil {
		return refuse("%v", err)
	}
	if err := checkGH(ctx, s.GH, i.OwnGroup); err != nil {
		return refuse("%v", err)
	}
	if err := verify.CheckIn(in); err != nil {
		return refuse("%v", err)
	}
	// The file comes after "--", so gh never reads it as an option.
	out, err := run(ctx, i.OwnGroup, s.GH, "attestation", "verify", "--bundle", in.Evidence,
		"--repo", p.Repository, "--cert-identity", p.GitHubIdentity(), "--cert-oidc-issuer", p.Issuer,
		"--deny-self-hosted-runners", "--format", "json", "--", in.File)
	if err != nil {
		return refuse("gh attestation verify failed: %v", err)
	}
	c, err := Claims(out, p, in.Name, in.SHA256)
	if err != nil {
		return refuse("%v", err)
	}
	return verify.Out{OK: true, Claims: c}
}

func settings(raw json.RawMessage) (Settings, error) {
	var s Settings
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&s); err != nil {
			return s, fmt.Errorf("the settings of verify-gh: %w; the only key is gh", err)
		}
	}
	if s.GH == "" {
		s.GH = DefaultGH
	}
	return s, nil
}

var ghVersionRE = regexp.MustCompile(`^gh version ([0-9]+)\.([0-9]+)\.([0-9]+)[ \n]`)

// CheckGH checks gh: an absolute path, a file that only the plugin's
// user (or root) can change, in safe folders, version MinGH or newer.
func CheckGH(ctx context.Context, gh string) error { return checkGH(ctx, gh, true) }

func checkGH(ctx context.Context, gh string, own bool) error {
	if !filepath.IsAbs(gh) || filepath.Clean(gh) != gh {
		return fmt.Errorf("gh %q is not a clean absolute path; fix the setting gh", gh)
	}
	uid := uint32(os.Getuid()) //nolint:gosec // a uid fits
	// gh may be root's or the plugin user's own file.
	if err := safedir.CheckFile(gh, 0, false); err != nil {
		if uid == 0 || safedir.CheckFile(gh, uid, false) != nil {
			return fmt.Errorf("gh: %w", err)
		}
	}
	if err := safedir.CheckParents(filepath.Dir(gh), uid); err != nil {
		return fmt.Errorf("gh: %w", err)
	}
	out, err := run(ctx, own, gh, "--version")
	if err != nil {
		return fmt.Errorf("%s --version: %w; install gh %s or newer", gh, err, MinGH)
	}
	m := ghVersionRE.FindStringSubmatch(string(out) + " ")
	if m == nil || !atLeast(m[1:], strings.Split(MinGH, ".")) {
		return fmt.Errorf("%s is not gh %s or newer; update gh", gh, MinGH)
	}
	return nil
}

func atLeast(have, want []string) bool {
	for i := range 3 {
		h, _ := strconv.Atoi(have[i])
		w, _ := strconv.Atoi(want[i])
		if h != w {
			return h > w
		}
	}
	return true
}

// run runs gh with no token, an empty home and an empty config. The
// plugin's time limit (the catalog) bounds it through ctx.
func run(ctx context.Context, own bool, gh string, args ...string) ([]byte, error) {
	home, err := os.MkdirTemp("", "pullgate-gh-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(home) }()
	cmd := exec.CommandContext(ctx, gh, args...) //nolint:gosec // gh, checked in CheckGH
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + home, "GH_CONFIG_DIR=" + home, "GH_NO_UPDATE_NOTIFIER=1", "GH_PROMPT_DISABLED=1", "GH_TELEMETRY=false", "GH_NO_EXTENSION_UPDATE_NOTIFIER=1", "NO_COLOR=1"}
	cmd.Dir = home
	// With own, the whole process group of gh is killed at the time
	// limit; else gh stays in the group of the plugin, which the catalog
	// kills. A child that keeps a pipe open does not hold the call.
	if own {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	}
	cmd.WaitDelay = 5 * time.Second
	var out, errOut limited
	out.max, errOut.max = maxOutput, 4096
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, plugin.CleanReason(strings.TrimSpace(errOut.String())))
	}
	if out.over {
		return nil, fmt.Errorf("the output of gh is over %d bytes", maxOutput)
	}
	return out.buf.Bytes(), nil
}

// limited keeps at most max bytes and notes when there was more. Its
// buffer is a named field, so os/exec can only write through Write.
type limited struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (l *limited) Write(b []byte) (int, error) {
	if room := l.max - l.buf.Len(); len(b) > room {
		l.over = true
		if room > 0 {
			l.buf.Write(b[:room])
		}
		return len(b), nil
	}
	return l.buf.Write(b)
}

func (l *limited) String() string { return l.buf.String() }

// result is the part of one result of gh attestation verify --format
// json that verify-gh reads.
type result struct {
	VerificationResult struct {
		Statement struct {
			PredicateType string `json:"predicateType"`
			Subject       []struct {
				Name   string            `json:"name"`
				Digest map[string]string `json:"digest"`
			} `json:"subject"`
		} `json:"statement"`
		Signature struct {
			Certificate struct {
				Issuer                     string `json:"issuer"`
				SubjectAlternativeName     string `json:"subjectAlternativeName"`
				SourceRepositoryURI        string `json:"sourceRepositoryURI"`
				SourceRepositoryIdentifier string `json:"sourceRepositoryIdentifier"`
				BuildSignerURI             string `json:"buildSignerURI"`
				SourceRepositoryRef        string `json:"sourceRepositoryRef"`
				RunnerEnvironment          string `json:"runnerEnvironment"`
			} `json:"certificate"`
		} `json:"signature"`
	} `json:"verificationResult"`
}

// Claims reads the output of gh attestation verify --format json, and
// answers the claims of the first result whose statement names the file
// name with the SHA-256 sum and that meets the policy p.
func Claims(out []byte, p verify.Policy, name, sum string) (verify.Claims, error) {
	var res []result
	if err := json.Unmarshal(out, &res); err != nil {
		return verify.Claims{}, fmt.Errorf("cannot read the JSON output of gh attestation verify: %w", err)
	}
	var first error
	for _, r := range res {
		v := r.VerificationResult
		for _, s := range v.Statement.Subject {
			if s.Name != name || !strings.EqualFold(s.Digest["sha256"], sum) {
				continue
			}
			ct := v.Signature.Certificate
			c := verify.Claims{
				SubjectName: s.Name, SubjectSHA256: strings.ToLower(s.Digest["sha256"]),
				Issuer: ct.Issuer, Identity: ct.SubjectAlternativeName,
				Repository:   strings.TrimPrefix(ct.SourceRepositoryURI, "https://github.com/"),
				RepositoryID: ct.SourceRepositoryIdentifier, Workflow: ct.BuildSignerURI,
				Ref: ct.SourceRepositoryRef, Runner: ct.RunnerEnvironment, PredicateType: v.Statement.PredicateType,
			}
			// The first result that meets the policy wins; an earlier
			// one that does not is skipped, not a refusal.
			err := verify.Check(p, name, sum, c)
			if err == nil {
				return c, nil
			}
			if first == nil {
				first = err
			}
		}
	}
	if first != nil {
		return verify.Claims{}, first
	}
	return verify.Claims{}, errors.New("no verified statement names the file with its SHA-256")
}
