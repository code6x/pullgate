package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/state"
)

func (f *fix) setWatch(paths string) {
	f.t.Helper()
	p := filepath.Join(f.base, "etc", name+".toml")
	b, err := os.ReadFile(p)
	if err != nil {
		f.t.Fatal(err)
	}
	s, _, _ := strings.Cut(string(b), "\n[watch]\n")
	f.write("etc/"+name+".toml", s+"\n[watch]\npaths = "+paths+"\n", 0o600)
}

func TestWatchPatterns(t *testing.T) {
	f := newFix(t)
	for paths, want := range map[string]string{
		`["gate/"]`:     `"gate/" can match no path, so it is read as "gate/**"`,
		`["./gate/**"]`: `Fix: write "gate/**"`,
		`["gate/[a"]`:   `Fix: write "gate/**"`,
	} {
		f.setWatch(paths)
		if n := f.run(); n != 1 || !strings.Contains(f.out.String(), "PROBLEM  instance "+name+": [watch]") || !strings.Contains(f.out.String(), want) {
			t.Errorf("%s: %d problems, want one with %q:\n%s", paths, n, want, f.out.String())
		}
	}
	for paths, want := range map[string]string{
		`["!gate/**"]`:     "it leaves nothing out",
		`["*.{yml,yaml}"]`: "write one pattern for each",
		`["gate/** "]`:     `Fix: use "gate/**"`,
	} {
		f.setWatch(paths)
		if n := f.run(); n != 0 || !strings.Contains(f.out.String(), "note     instance "+name+": [watch]") || !strings.Contains(f.out.String(), want) {
			t.Errorf("%s: %d problems, want a note with %q:\n%s", paths, n, want, f.out.String())
		}
	}
}

// TestWatchFolderName: the plain name of a folder of the applied commit
// is a note, unless another pattern covers the folder.
func TestWatchFolderName(t *testing.T) {
	f := newFix(t)
	sd := state.Dir{Path: filepath.Join(f.base, "state", name)}
	f.remote.Commit("folders", map[string]string{"gate/a": "1\n", "deep/policy/b": "1\n"})
	if err := os.Remove(sd.Repo()); err != nil {
		t.Fatal(err)
	}
	g := &gitx.Git{Dir: sd.Repo(), Home: sd.Path, UID: f.o.UID}
	if err := g.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	sha, err := g.Fetch(context.Background(), f.remote.Bare, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := sd.Save(&state.State{Version: 1, Applied: sha}); err != nil {
		t.Fatal(err)
	}
	for paths, note := range map[string]string{
		`["gate"]`:                `Fix: use "gate/**"`,
		`["deep/policy"]`:         `Fix: use "deep/policy/**"`,
		`["policy"]`:              `Fix: use "deep/policy/**"`,
		`["gate", "gate/**"]`:     "",
		`["gate", "**"]`:          "",
		`["value", "gate/a"]`:     "",
		`["gate/**", "missing"]`:  "",
		`["gate", "gate/*.toml"]`: `Fix: use "gate/**"`,
		`["gate", "gate/*/*"]`:    `Fix: use "gate/**"`,
		`["gate", "gate/?/**"]`:   `Fix: use "gate/**"`,
		`["gate", "*/**"]`:        "",
		`["policy", "policy/**"]`: `Fix: use "deep/policy/**"`,
		`["policy", "deep/**"]`:   "",
	} {
		f.setWatch(paths)
		n := f.run()
		out := f.out.String()
		if n != 0 || (note == "" && strings.Contains(out, "[watch]")) || (note != "" && !strings.Contains(out, note)) {
			t.Errorf("%s: %d problems, want the note %q:\n%s", paths, n, note, out)
		}
	}
}

func TestWatchHintOfTheFolderDir(t *testing.T) {
	if h := watchHint("apps/a/gate/**", "apps/a", nil, nil); !strings.Contains(h, `Fix: use "gate/**"`) {
		t.Error(h)
	}
	if h := watchHint("gate/**", "apps/a", []string{"gate"}, []string{"gate/**"}); h != "" {
		t.Error(h)
	}
}
