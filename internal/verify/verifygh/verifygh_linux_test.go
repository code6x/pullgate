package verifygh

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/testgit"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifytest"
)

// fakeGH writes a fake gh into a private folder. It prints version, and
// for attestation verify it writes its arguments to dir/args and prints
// the bundle: the fake bundle is the JSON output of gh. A bundle that
// starts with BROKEN is a bad signature: gh prints the rest, and exits 1.
func fakeGH(t *testing.T, version string) (gh, dir string) {
	t.Helper()
	dir = testgit.PrivateDir(t)
	gh = filepath.Join(dir, "gh")
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo "gh version ` + version + ` (2026-01-01)"; exit 0; fi
printf '%s\n' "$@" > ` + dir + `/args
env > ` + dir + `/env
b=
while [ $# -gt 0 ]; do
  if [ "$1" = --bundle ]; then b=$2; fi
  shift
done
[ -f "$b" ] || { echo "no bundle" >&2; exit 1; }
case "$(head -c 6 "$b")" in BROKEN) tail -n +2 "$b"; echo "signature does not verify" >&2; exit 1;; esac
cat "$b"
`
	if err := os.WriteFile(gh, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return gh, dir
}

// resultOf is one result of gh's JSON output that signs c.
func resultOf(c verify.Claims) result {
	var r result
	v := &r.VerificationResult
	v.Statement.PredicateType = c.PredicateType
	v.Statement.Subject = append(v.Statement.Subject, struct {
		Name   string            `json:"name"`
		Digest map[string]string `json:"digest"`
	}{c.SubjectName, map[string]string{"sha256": c.SubjectSHA256}})
	ct := &v.Signature.Certificate
	ct.Issuer, ct.SubjectAlternativeName = c.Issuer, c.Identity
	if c.Repository != "" {
		ct.SourceRepositoryURI = "https://github.com/" + c.Repository
	}
	ct.SourceRepositoryIdentifier, ct.BuildSignerURI = c.RepositoryID, c.Workflow
	ct.SourceRepositoryRef, ct.RunnerEnvironment = c.Ref, c.Runner
	return r
}

func write(t *testing.T, dir, prefix string, rs ...result) string {
	t.Helper()
	b, _ := json.Marshal(rs)
	p := filepath.Join(dir, "bundle.json")
	if err := os.WriteFile(p, append([]byte(prefix), b...), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// bundle is the fake bundle of c.
func bundle(t *testing.T, dir string, c verify.Claims) string {
	t.Helper()
	return write(t, dir, "", resultOf(c))
}

func settingsOf(gh string) json.RawMessage {
	b, _ := json.Marshal(Settings{GH: gh})
	return b
}

func TestConformance(t *testing.T) {
	gh, _ := fakeGH(t, MinGH)
	verifytest.Run(t, verifytest.Plugin{
		ID: verify.GH, Impl: &Impl{OwnGroup: true}, Settings: settingsOf(gh), Evidence: bundle,
		// gh prints good claims but exits 1: a refusal.
		Broken: func(t *testing.T, dir string, c verify.Claims) string {
			return write(t, dir, "BROKEN\n", resultOf(c))
		},
	})
}

// call runs verify for the good claims of a file, with settings s.
func call(t *testing.T, s json.RawMessage) error {
	t.Helper()
	dir := t.TempDir()
	f := filepath.Join(dir, "recipe.tar.gz")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"
	ev := bundle(t, dir, verifytest.GitHubClaims(verifytest.GitHubPolicy, "recipe.tar.gz", sum))
	in := verify.In{File: f, Name: "recipe.tar.gz", SHA256: sum, Evidence: ev, Policy: verifytest.GitHubPolicy, Settings: s}
	_, err := verify.Verify(context.Background(), verifytest.Serve{Impl: &Impl{}}, verify.GH, in)
	return err
}

func TestFlags(t *testing.T) {
	gh, dir := fakeGH(t, "2.94.1")
	if err := call(t, settingsOf(gh)); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "args"))
	if err != nil {
		t.Fatal(err)
	}
	args := string(b)
	p := verifytest.GitHubPolicy
	for _, want := range []string{
		"attestation\nverify\n", "--repo\n" + p.Repository + "\n",
		"--cert-identity\n" + p.GitHubIdentity() + "\n", "--cert-oidc-issuer\n" + verify.GitHubIssuer + "\n",
		"--deny-self-hosted-runners\n", "--format\njson\n--\n",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("the arguments of gh have no %q:\n%s", want, args)
		}
	}
}

func TestRefusesAnOldGH(t *testing.T) {
	gh, _ := fakeGH(t, "2.92.9")
	if err := call(t, settingsOf(gh)); err == nil || !strings.Contains(err.Error(), "not gh "+MinGH) {
		t.Fatalf("err = %v, want a refusal of an old gh", err)
	}
}

func TestRefusesABannerBeforeTheVersion(t *testing.T) {
	gh, _ := fakeGH(t, MinGH)
	if err := os.WriteFile(gh, []byte("#!/bin/sh\necho 'banner'; echo 'gh version 2.100.0 (2026-01-01)'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := call(t, settingsOf(gh)); err == nil || !strings.Contains(err.Error(), "not gh") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

func TestRefusesAGHOthersCanChange(t *testing.T) {
	gh, _ := fakeGH(t, MinGH)
	if err := os.Chmod(gh, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := call(t, settingsOf(gh)); err == nil {
		t.Fatal("a gh that others can write was used")
	}
}

func TestRefusesBadSettings(t *testing.T) {
	gh, _ := fakeGH(t, MinGH)
	for name, s := range map[string]json.RawMessage{
		"relative path": settingsOf("gh"),
		"unclean path":  settingsOf(filepath.Dir(gh) + "/./gh"),
		"unknown key":   json.RawMessage(`{"gh":"` + gh + `","insecure":true}`),
		"missing gh":    settingsOf(filepath.Join(filepath.Dir(gh), "nothing")),
	} {
		if err := call(t, s); err == nil {
			t.Errorf("%s: settings were accepted", name)
		}
	}
}

func TestClaimsPicksAResultThatMeetsThePolicy(t *testing.T) {
	p, sum := verifytest.GitHubPolicy, strings.Repeat("a", 64)
	good := verifytest.GitHubClaims(p, "f", sum)
	selfHosted := good
	selfHosted.Runner = "self-hosted"
	other := verifytest.GitHubClaims(p, "other", strings.Repeat("b", 64))
	upper := resultOf(good)
	upper.VerificationResult.Statement.Subject[0].Digest["sha256"] = strings.ToUpper(sum)
	out, _ := json.Marshal([]result{resultOf(other), resultOf(selfHosted), upper})
	c, err := Claims(out, p, "f", sum)
	if err != nil {
		t.Fatal(err)
	}
	if c.SubjectSHA256 != sum || c.Runner != verify.GitHubHosted || c.Repository != p.Repository {
		t.Fatalf("claims = %+v", c)
	}
	// Only results that do not meet the policy: the reason of the first.
	out, _ = json.Marshal([]result{resultOf(selfHosted)})
	if _, err := Claims(out, p, "f", sum); err == nil || !strings.Contains(err.Error(), "runner") {
		t.Fatalf("err = %v", err)
	}
	if _, err := Claims(out, p, "f", strings.Repeat("c", 64)); err == nil {
		t.Fatal("a file with another SHA-256 got claims")
	}
	if _, err := Claims([]byte("not json"), p, "f", sum); err == nil {
		t.Fatal("output that is not JSON got claims")
	}
	// A repository of another host keeps its full URL, so it is refused.
	r := resultOf(good)
	r.VerificationResult.Signature.Certificate.SourceRepositoryURI = "https://git.example.com/" + p.Repository
	out, _ = json.Marshal([]result{r})
	if _, err := Claims(out, p, "f", sum); err == nil {
		t.Fatal("a repository of another host was accepted")
	}
}

func TestRunRefusesTooMuchOutput(t *testing.T) {
	dir := testgit.PrivateDir(t)
	big := filepath.Join(dir, "big")
	// Good JSON of more than 4 MiB.
	script := "#!/bin/sh\nprintf '['; i=0; while [ $i -lt 70000 ]; do printf '{\"x\":\"%060d\"},' 0; i=$((i+1)); done; printf '{}]'\n"
	if err := os.WriteFile(big, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := run(context.Background(), true, big); err == nil || !strings.Contains(err.Error(), "over") {
		t.Fatalf("err = %v, want a refusal of too much output", err)
	}
}

// A gh that leaves a child with its stdout open does not hold the call
// past the time limit: the process group is killed.
func TestRunKillsTheProcessGroup(t *testing.T) {
	dir := testgit.PrivateDir(t)
	hang := filepath.Join(dir, "hang")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := run(ctx, true, hang); err == nil {
		t.Fatal("a gh that hangs gave no error")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("run waited %s", d)
	}
}

// Without OwnGroup (through the catalog) gh stays in the process group
// of the plugin, so the catalog's kill of that group ends gh too.
func TestRunGroup(t *testing.T) {
	dir := testgit.PrivateDir(t)
	pg := filepath.Join(dir, "pg")
	if err := os.WriteFile(pg, []byte("#!/bin/sh\ncut -d' ' -f5 /proc/$$/stat\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	mine := strconv.Itoa(syscall.Getpgrp())
	out, err := run(context.Background(), false, pg)
	if err != nil || strings.TrimSpace(string(out)) != mine {
		t.Fatalf("without own group: pgid %q, want %s (%v)", out, mine, err)
	}
	out, err = run(context.Background(), true, pg)
	if err != nil || strings.TrimSpace(string(out)) == mine {
		t.Fatalf("with own group: pgid %q, the same as this process (%v)", out, err)
	}
}

func TestLimitedOutput(t *testing.T) {
	var l limited
	l.max = 4
	_, _ = l.Write([]byte("abc"))
	_, _ = l.Write([]byte("def"))
	if !l.over || l.String() != "abcd" {
		t.Fatalf("limited = %q over=%v", l.String(), l.over)
	}
}

// TestGHEnvironment: gh runs with no token, no telemetry and no notices,
// whatever the environment of pullgate holds.
func TestGHEnvironment(t *testing.T) {
	t.Setenv("GH_TOKEN", "made-up-token")
	gh, dir := fakeGH(t, MinGH)
	if err := call(t, settingsOf(gh)); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "env"))
	if err != nil {
		t.Fatal(err)
	}
	env := string(b)
	for _, want := range []string{"GH_TELEMETRY=false\n", "GH_NO_EXTENSION_UPDATE_NOTIFIER=1\n", "GH_NO_UPDATE_NOTIFIER=1\n", "GH_PROMPT_DISABLED=1\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("gh got no %q", strings.TrimSpace(want))
		}
	}
	if strings.Contains(env, "GH_TOKEN") {
		t.Error("gh got GH_TOKEN")
	}
}
