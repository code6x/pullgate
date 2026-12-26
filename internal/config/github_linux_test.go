package config

import (
	"strings"
	"testing"
	"time"
)

func ghConfig(url, block string) string {
	return strings.Replace(good, "ssh://git@git.example.com/owner/config-repo.git", url, 1) + block
}

const ghBlock = `
[github]
repository = "owner/config-repo"
environment = "example-host"
token_file = "/etc/pullgate/x.github-token"
`

func TestGitHubBlock(t *testing.T) {
	c, err := Load(write(t, good, 0o600), "x", uid())
	if err != nil || c.GitHub != nil {
		t.Fatalf("no block: %+v %v", c.GitHub, err)
	}
	c, err = Load(write(t, good+ghBlock, 0o600), "x", uid())
	if err != nil || c.GitHub == nil || c.GitHub.API() != DefaultGitHubAPI || c.GitHub.APIURL != "" || c.GitHub.Environment != "example-host" {
		t.Fatalf("block: %+v %v", c.GitHub, err)
	}
}

// Each form of a GitHub url matches without case and without .git; a
// url of another host is not compared.
func TestGitHubRepoMatch(t *testing.T) {
	for _, u := range []string{
		"git@github.com:owner/config-repo.git", "git@github.com:Owner/Config-Repo", "git@GitHub.com:owner/config-repo",
		"ssh://git@github.com/owner/config-repo.git", "ssh://git@github.com/OWNER/config-repo",
		"ssh://git@ssh.github.com:443/owner/config-repo.git", "ssh://git@ssh.github.com:443/owner/config-repo",
		"ssh://git@git.example.com/other/repo.git",
	} {
		if _, err := Load(write(t, ghConfig(u, ghBlock), 0o600), "x", uid()); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{
		"git@github.com:owner/other-repo.git", "git@github.com:other/config-repo",
		"ssh://git@github.com/owner/config-repo2.git", "ssh://git@ssh.github.com:443/someone/config-repo",
		"ssh://git@github.com/owner/config-repo/extra",
	} {
		_, err := Load(write(t, ghConfig(u, ghBlock), 0o600), "x", uid())
		if err == nil || !strings.Contains(err.Error(), "[github] repository") || !strings.Contains(err.Error(), "Fix:") {
			t.Errorf("%s: a mismatch must be a config error: %v", u, err)
		}
	}
}

func TestGitHubBlockRefused(t *testing.T) {
	rep := func(a, b string) string { return good + strings.Replace(ghBlock, a, b, 1) }
	cases := map[string]string{
		"no repository":     rep(`repository = "owner/config-repo"`, ""),
		"bad repository":    rep("owner/config-repo", "owner/config-repo/x"),
		"repository .git":   rep("owner/config-repo", "owner/config-repo.git"),
		"repository ..":     rep("owner/config-repo", "owner/.."),
		"repository .":      rep("owner/config-repo", "owner/."),
		"no environment":    rep(`environment = "example-host"`, ""),
		"bad environment":   rep("example-host", "Example Host"),
		"no token_file":     rep(`token_file = "/etc/pullgate/x.github-token"`, ""),
		"relative token":    rep("/etc/pullgate/x.github-token", "x.github-token"),
		"unclean token":     rep("/etc/pullgate/x.github-token", "/etc/pullgate/../x"),
		"http api":          good + ghBlock + `api_url = "http://api.github.example"` + "\n",
		"user info api":     good + ghBlock + `api_url = "https://u@api.github.com"` + "\n",
		"bad user info api": good + ghBlock + `api_url = "https://u:p@api.github.com:bad"` + "\n",
		"unknown key":       good + ghBlock + `token = "x"` + "\n",
		"key in upper case": good + strings.Replace(ghBlock, "repository", "Repository", 1),
	}
	for n, body := range cases {
		_, err := Load(write(t, body, 0o600), "x", uid())
		if err == nil {
			t.Errorf("%s: no error", n)
			continue
		}
		if strings.Contains(err.Error(), "u@") || strings.Contains(err.Error(), "u:p@") {
			t.Errorf("%s: the error must not quote user info: %v", n, err)
		}
		if strings.Contains(n, "api") && !strings.Contains(err.Error(), DefaultGitHubAPI) {
			t.Errorf("%s: the fix must name %s: %v", n, DefaultGitHubAPI, err)
		}
	}
	if _, err := Load(write(t, good+ghBlock+`api_url = "http://127.0.0.1:8080"`+"\n", 0o600), "x", uid()); err != nil {
		t.Fatalf("a test server on 127.0.0.1 is allowed: %v", err)
	}
}

// The old block is a [[sink]] of sink-github, once, marked legacy; a
// [[sink]] of the same name is an error.
func TestGitHubBlockIsALegacySink(t *testing.T) {
	c, err := Load(write(t, good+ghBlock, 0o600), "x", uid())
	if err != nil || len(c.Sinks) != 1 {
		t.Fatalf("%+v %v", c.Sinks, err)
	}
	s := c.Sinks[0]
	if !s.Legacy || s.Name != LegacyGitHubSink || s.Plugin != LegacyGitHubPlugin || s.SecretFile != "/etc/pullgate/x.github-token" ||
		s.Settings["repository"] != "owner/config-repo" || s.Settings["environment"] != "example-host" || s.Settings["api_url"] != nil {
		t.Fatalf("%+v", s)
	}
	if err := c.validate(); err != nil || len(c.Sinks) != 1 {
		t.Fatalf("a second validate must not add it again: %+v %v", c.Sinks, err)
	}
	c, err = Load(write(t, good+ghBlock+"api_url = \"https://ghe.example.com/api/v3\"\n", 0o600), "x", uid())
	if err != nil || c.Sinks[0].Settings["api_url"] != "https://ghe.example.com/api/v3" {
		t.Fatalf("%+v %v", c.Sinks, err)
	}
	other := "\n[[sink]]\nname = \"hooks\"\nplugin = \"code6x.pullgate/sink-http\"\n"
	c, err = Load(write(t, good+other+ghBlock, 0o600), "x", uid())
	if err != nil || len(c.Sinks) != 2 || c.Sinks[0].Legacy || !c.Sinks[1].Legacy {
		t.Fatalf("%+v %v", c.Sinks, err)
	}
	for _, both := range []string{
		"\n[[sink]]\nname = \"github\"\nplugin = \"example.tools/sink-other\"\n",
		"\n[[sink]]\nname = \"gh-prod\"\nplugin = \"code6x.pullgate/sink-github\"\n",
	} {
		_, err = Load(write(t, good+both+ghBlock, 0o600), "x", uid())
		if err == nil || !strings.Contains(err.Error(), "[github]") || !strings.Contains(err.Error(), "Fix:") {
			t.Fatalf("a [[sink]] of sink-github, or named github, next to [github]: %v", err)
		}
	}
	// A [[sink]] of sink-github names the repo that pullgate fetches.
	gh := "\n[[sink]]\nname = \"github\"\nplugin = \"code6x.pullgate/sink-github\"\nsettings = { repository = \"owner/other-repo\", environment = \"example-host\" }\n"
	_, err = Load(write(t, ghConfig("git@github.com:owner/config-repo.git", gh), 0o600), "x", uid())
	if err == nil || !strings.Contains(err.Error(), "is not the repo of [repo] url") {
		t.Fatalf("%v", err)
	}
	if _, err = Load(write(t, ghConfig("git@github.com:owner/other-repo.git", gh), 0o600), "x", uid()); err != nil {
		t.Fatal(err)
	}
}

const promoBlock = `
[promotion]
from = "test-host"
`

// ghSink is a [[sink]] of sink-github with no [github] block.
func ghSink(name, env string) string {
	return "\n[[sink]]\nname = \"" + name + "\"\nplugin = \"code6x.pullgate/sink-github\"\nsecret_file = \"/etc/pullgate/x." + name + "-token\"\n[sink.settings]\nrepository = \"owner/config-repo\"\nenvironment = \"" + env + "\"\n"
}

func mineSink(name string) string {
	return "\n[[sink]]\nname = \"" + name + "\"\nplugin = \"example.org/sink-mine\"\n"
}

func httpSink(name string) string {
	return "\n[[sink]]\nname = \"" + name + "\"\nplugin = \"code6x.pullgate/sink-http\"\n"
}

// Without [promotion] sink (code6x/pullgate#239): the one sink of
// sink-github also next to other sinks; with none of it, the one sink that
// is not sink-http.
func TestPromotionDefaultSink(t *testing.T) {
	for n, c := range map[string]struct{ sinks, want string }{
		"github among others":     {mineSink("mine") + mineSink("yours") + httpSink("hooks") + ghSink("deploys", "example-host"), "deploys"},
		"[github] among others":   {mineSink("mine") + httpSink("hooks") + ghBlock, LegacyGitHubSink},
		"one other sink":          {mineSink("mine"), "mine"},
		"one other and sink-http": {httpSink("hooks") + mineSink("mine") + httpSink("more"), "mine"},
	} {
		l, err := Load(write(t, good+c.sinks+promoBlock, 0o600), "x", uid())
		if err != nil || l.PromotionSink() == nil || l.PromotionSink().Name != c.want {
			t.Errorf("%s: want sink %s: %v", n, c.want, err)
		}
	}
}

// The promotion rule asks a sink: the one of sink-github by default, or
// the one that [promotion] sink names (code6x/pullgate#131).
func TestPromotionSink(t *testing.T) {
	c, err := Load(write(t, good+ghBlock+promoBlock, 0o600), "x", uid())
	if err != nil || c.PromotionSink() == nil || c.PromotionSink().Name != LegacyGitHubSink || !c.PromotionSink().Legacy {
		t.Fatalf("[github]: %+v %v", c.PromotionSink(), err)
	}
	c, err = Load(write(t, good+ghSink("deploys", "example-host")+promoBlock, 0o600), "x", uid())
	if err != nil || c.PromotionSink() == nil || c.PromotionSink().Name != "deploys" {
		t.Fatalf("a [[sink]] of sink-github: %+v %v", c.PromotionSink(), err)
	}
	c, err = Load(write(t, good+ghSink("a", "example-host")+ghSink("b", "example-host")+promoBlock+"sink = \"b\"\n", 0o600), "x", uid())
	if err != nil || c.PromotionSink() == nil || c.PromotionSink().Name != "b" {
		t.Fatalf("sink named: %+v %v", c.PromotionSink(), err)
	}
	other := "\n[[sink]]\nname = \"mine\"\nplugin = \"example.org/sink-mine\"\n"
	c, err = Load(write(t, good+other+promoBlock+"sink = \"mine\"\n", 0o600), "x", uid())
	if err != nil || c.PromotionSink() == nil || c.PromotionSink().Plugin != "example.org/sink-mine" {
		t.Fatalf("another plugin, named: %+v %v", c.PromotionSink(), err)
	}
	// Another plugin's settings mean what that plugin says.
	mine := "\n[[sink]]\nname = \"mine\"\nplugin = \"example.org/sink-mine\"\n[sink.settings]\nenvironment = \"test-host\"\n"
	if _, err := Load(write(t, good+mine+promoBlock+"sink = \"mine\"\n", 0o600), "x", uid()); err != nil {
		t.Fatalf("the environment of another plugin: %v", err)
	}
	c, err = Load(write(t, good+ghBlock, 0o600), "x", uid())
	if err != nil || c.PromotionSink() != nil {
		t.Fatalf("no [promotion]: %+v %v", c.PromotionSink(), err)
	}
}

func TestPromotionBlock(t *testing.T) {
	c, err := Load(write(t, good+ghBlock, 0o600), "x", uid())
	if err != nil || c.Promotion != nil {
		t.Fatalf("no block: %+v %v", c.Promotion, err)
	}
	c, err = Load(write(t, good+ghBlock+promoBlock, 0o600), "x", uid())
	if err != nil || c.Promotion == nil || c.Promotion.From != "test-host" || c.Promotion.MinAge != 0 || c.Promotion.MinAgeText != "" {
		t.Fatalf("block with the default min_age: %+v %v", c.Promotion, err)
	}
	for text, want := range map[string]time.Duration{"0s": 0, "90m": 90 * time.Minute, "720h": MaxPromotionAge} {
		c, err = Load(write(t, good+ghBlock+promoBlock+"min_age = \""+text+"\"\n", 0o600), "x", uid())
		if err != nil || c.Promotion.MinAge != want || c.Promotion.MinAgeText != text {
			t.Fatalf("min_age %s: %+v %v", text, c.Promotion, err)
		}
	}
}

func TestPromotionBlockRefused(t *testing.T) {
	cases := map[string]struct{ body, key string }{
		"no [github]":       {good + promoBlock, "[promotion]: it needs a [[sink]] whose plugin answers promotion, for example code6x.pullgate/sink-github"},
		"only sink-http":    {good + httpSink("hooks") + promoBlock, "it needs a [[sink]] whose plugin answers promotion"},
		"two sink-http":     {good + httpSink("hooks") + httpSink("more") + promoBlock, "it needs a [[sink]] whose plugin answers promotion"},
		"two other sinks":   {good + httpSink("hooks") + mineSink("mine") + mineSink("yours") + promoBlock, "[promotion] sink: it is not set, and more than one [[sink]] may answer promotion (mine, yours). Fix: set sink"},
		"two github, other": {good + mineSink("mine") + ghSink("a", "example-host") + ghSink("b", "example-host") + promoBlock, "two sinks of code6x.pullgate/sink-github (a and b)"},
		"unknown sink":      {good + ghBlock + promoBlock + "sink = \"nope\"\n", "[promotion] sink: \"nope\" is not the name of a [[sink]]"},
		"two github sinks":  {good + ghSink("a", "example-host") + ghSink("b", "example-host") + promoBlock, "two sinks of code6x.pullgate/sink-github (a and b)"},
		"own env of a sink": {good + ghSink("deploys", "test-host") + promoBlock, "is the environment of this instance (the settings of sink deploys)"},
		"own env, named":    {good + ghSink("a", "example-host") + ghSink("b", "test-host") + promoBlock + "sink = \"b\"\n", "settings of sink b"},
		"no from":           {good + ghBlock + "\n[promotion]\nmin_age = \"1h\"\n", "[promotion] from"},
		"bad from":          {good + ghBlock + "\n[promotion]\nfrom = \"Test Host\"\n", "[promotion] from"},
		"the own env":       {good + ghBlock + "\n[promotion]\nfrom = \"example-host\"\n", "is the environment of this instance"},
		"min_age too long":  {good + ghBlock + promoBlock + "min_age = \"721h\"\n", "[promotion] min_age"},
		"min_age negative":  {good + ghBlock + promoBlock + "min_age = \"-1s\"\n", "[promotion] min_age"},
		"min_age bad":       {good + ghBlock + promoBlock + "min_age = \"a day\"\n", "[promotion] min_age"},
		"min_age a number":  {good + ghBlock + promoBlock + "min_age = 60\n", "min_age"},
		"unknown key":       {good + ghBlock + promoBlock + "environment = \"x\"\n", "environment"},
		"two from":          {good + ghBlock + promoBlock + "from = \"other-host\"\n", "from"},
		"from a list":       {good + ghBlock + "\n[promotion]\nfrom = [\"a\", \"b\"]\n", "from"},
		"github after only": {good + promoBlock + ghBlock, ""},
	}
	for n, c := range cases {
		_, err := Load(write(t, c.body, 0o600), "x", uid())
		if c.key == "" {
			if err != nil {
				t.Errorf("%s: %v", n, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.key) {
			t.Errorf("%s: want an error with %q: %v", n, c.key, err)
		}
		if err != nil && strings.Contains(n, "from") && !strings.Contains(err.Error(), "Fix:") && n != "two from" && n != "from a list" {
			t.Errorf("%s: the error must say how to fix it: %v", n, err)
		}
	}
}

func TestDeployKeyURL(t *testing.T) {
	const page = "https://github.com/example-org/config-repo/settings/keys/new"
	for url, want := range map[string]string{
		"git@github.com:example-org/config-repo.git":               page,
		"ssh://git@github.com/example-org/config-repo":             page,
		"ssh://git@ssh.github.com:443/example-org/config-repo.git": page,
		"git@git.example.com:example-org/config-repo.git":          "",
		"git@github.com:example-org":                               "",
		"git@github.com:example-org/a/b":                           "",
		"git@github.com:example-org/a?b=<c>":                       "",
		"/srv/config-repo.git":                                     "",
	} {
		if got := DeployKeyURL(url); got != want {
			t.Errorf("DeployKeyURL(%q) = %q, want %q", url, got, want)
		}
	}
}
