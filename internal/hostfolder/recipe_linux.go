package hostfolder

import (
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/source"
)

// Recipe is NAME.recipe.toml: the recipe that the instance is set up
// from. It names the recipe by its URL, or by project, version, file,
// source and base.
type Recipe struct {
	URL            string `toml:"recipe"`
	Project        string `toml:"project"`
	Version        string `toml:"version"`
	File           string `toml:"file"`
	Source         string `toml:"source"`
	Base           string `toml:"base"`
	SHA256         string `toml:"sha256"`
	RecipeInstance string `toml:"recipe_instance"`
	SignerWorkflow string `toml:"signer_workflow"`

	// Src is the recipe, checked.
	Src recipe.Source `toml:"-"`
}

// Dir is the folder of the recipe below base, the folder of the recipes.
func (r *Recipe) Dir(base string) string {
	return filepath.Join(base, r.Src.Owner, r.Src.Repo, r.Src.Version)
}

// sameUnpack reports whether recipe.Fetcher takes the folder Dir that it
// unpacked for r also for o, a recipe with the same Dir: the same tarball, from
// a URL or from the same file of the same release source.
func (r *Recipe) sameUnpack(o *Recipe) bool {
	return r.SHA256 == o.SHA256 && (r.Src == o.Src || r.Src.URL != "" && o.Src.URL != "")
}

var sumRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func parseRecipe(file string, b []byte, o Options) (*Recipe, error) {
	r := &Recipe{}
	fail := func(key, format string, a ...any) (*Recipe, error) {
		return nil, fmt.Errorf("%s: %s: %w", file, key, fmt.Errorf(format, a...))
	}
	md, err := toml.Decode(string(b), r)
	if err != nil {
		return nil, fmt.Errorf("%s: %w. Fix: correct the TOML", file, err)
	}
	if err := config.ExactKeys(md); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return fail(u[0].String(), "unknown key. Fix: use only recipe (or project, version, file, source and base), sha256, recipe_instance and signer_workflow")
	}
	named := r.Project != "" || r.Version != "" || r.File != "" || r.Source != "" || r.Base != ""
	switch {
	case r.URL != "" && named:
		return fail("recipe", "it is set together with project, version, file, source or base. Fix: give recipe (a URL of a GitHub release), or the other keys")
	case r.URL != "":
		if r.Src, err = recipe.ParseURL(r.URL); err != nil {
			// Not its own text: it names command line flags, and may show
			// a URL that holds a secret.
			return fail("recipe", "it is not the URL of a file of a GitHub release; it is not shown, as it may hold a secret. Fix: give https://github.com/OWNER/REPO/releases/download/vX.Y.Z/FILE.tar.gz, or use project, version, file, source and base for another release source")
		}
	case !named:
		return fail("recipe", "it is missing. Fix: give the URL of the recipe file of a GitHub release, or project, version, file, source and base")
	case !plugin.ValidID(r.Source) || r.Source == source.GitHub:
		return fail("source", "%q is not the plugin ID of another release source. Fix: name a source of %s, or give recipe = \"URL\" for a GitHub release", r.Source, plugin.File)
	case !config.ValidSourceBase(r.Base):
		return fail("base", "it is not https://HOST[/PATH] (no user, query or trailing /); it is not shown, as it may hold a password. Fix: give the base URL of the release source")
	default:
		if r.Src, err = recipe.NewSource(r.Source, r.Base, r.Project, r.Version, r.File); err != nil {
			return fail("project, version or file", "one of them is not good. Fix: write project = \"OWNER/REPO\", version = \"X.Y.Z\" and file = \"FILE.tar.gz\" (A-Z a-z 0-9 _ . + -)")
		}
	}
	switch {
	case r.Src.Test && !o.Test:
		return fail("recipe", "it is on a test server. Fix: use a release on https")
	case !sumRE.MatchString(r.SHA256):
		return fail("sha256", "it is not 64 hex digits in lower case. Fix: give the SHA-256 of the recipe file (sha256sum FILE)")
	case r.RecipeInstance != "" && !config.ValidName(r.RecipeInstance):
		return fail("recipe_instance", "%q is not an instance name. Fix: give the name from the manifest of the recipe, or remove the key", r.RecipeInstance)
	case r.SignerWorkflow != "" && !config.ValidSignerWorkflow(r.SignerWorkflow):
		return fail("signer_workflow", "%q is not a workflow file. Fix: give .github/workflows/NAME.yml, or remove the key for %s", r.SignerWorkflow, config.DefaultSignerWorkflow)
	}
	return r, nil
}
