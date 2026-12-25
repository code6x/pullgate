package doctor

import (
	"context"
	"path"
	"strconv"
	"strings"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gate"
	"github.com/code6x/pullgate/internal/message"
)

// watch checks the [watch] patterns: one that can match no path is a
// problem, and one that is legal but likely watches less than its owner
// thinks is a note. With stateOK, the owners and the modes of the state
// are right, so it reads the applied commit too.
func (d *doc) watch(ctx context.Context, what string, cfg *config.Instance, env *gate.Env, stateOK bool) {
	for _, p := range cfg.Watch.Problems() {
		d.problem(what, "[watch] paths of "+cfg.Path+": "+p.String()+" for now; a later release refuses it. Fix: write "+strconv.Quote(p.Read)+", or the exact paths")
	}
	var folders []string
	if stateOK {
		folders = appliedFolders(ctx, env)
	}
	patterns := cfg.Watch.Patterns()
	for _, p := range patterns {
		if hint := watchHint(p, cfg.Repo.Dir, folders, patterns); hint != "" {
			d.note(what, "[watch] paths of "+cfg.Path+": "+hint)
		}
	}
}

// appliedFolders are the folders of the applied commit; none before the
// first apply, or when git cannot read it.
func appliedFolders(ctx context.Context, env *gate.Env) []string {
	st, err := env.Dir.Load()
	if err != nil || st.Applied == "" {
		return nil
	}
	folders, err := env.Git.Folders(ctx, st.Applied)
	if err != nil {
		return nil
	}
	return folders
}

// watchHint says why the pattern p likely misses changes, or "".
func watchHint(p, dir string, folders, patterns []string) string {
	q := strconv.Quote(p)
	switch {
	case dir != "" && strings.HasPrefix(p, dir+"/"):
		return q + " starts with [repo] dir, but the patterns are relative to that folder. Fix: use " + strconv.Quote(strings.TrimPrefix(p, dir+"/"))
	case strings.TrimSpace(p) != p:
		return q + " starts or ends with a space, which is part of the name. Fix: use " + strconv.Quote(strings.TrimSpace(p))
	case strings.HasPrefix(p, "!"):
		return q + " watches files whose name starts with \"!\"; it leaves nothing out. Fix: remove it"
	case strings.Contains(p, "{") && strings.Contains(p, "}"):
		return q + " watches names with { and } in them; there are no alternatives in a pattern. Fix: write one pattern for each"
	case strings.ContainsAny(p, `*?[\`):
		return ""
	}
	for _, f := range folders {
		if f != p && (strings.Contains(p, "/") || path.Base(f) != p) {
			continue
		}
		covered := false
		for _, o := range patterns {
			covered = covered || coversFolder(o, f)
		}
		if !covered {
			return q + " is a folder of the applied commit (" + strconv.Quote(f) + "), and a pattern without \"/**\" matches only a file. Fix: use " + strconv.Quote(f+"/**")
		}
	}
	return ""
}

// coversFolder says whether the pattern matches every path in the folder:
// it is "**", or it ends in "/**" and matches the folder or one above it.
func coversFolder(pattern, folder string) bool {
	if pattern == "**" {
		return true
	}
	for ; strings.HasSuffix(pattern, "/**") && folder != "."; folder = path.Dir(folder) {
		if message.Match(pattern, folder) {
			return true
		}
	}
	return false
}
