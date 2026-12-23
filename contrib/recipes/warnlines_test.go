//go:build linux

package recipes_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// worstFirst checks a summary with too many warnings: at most 10 WARN:
// lines, before all other lines, each shorter than the cut of root (200
// characters), with each of want in them in this order.
func worstFirst(t *testing.T, out string, want ...string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	n := 0
	for n < len(lines) && strings.HasPrefix(lines[n], "WARN: ") {
		if len([]rune(lines[n])) > 206 {
			t.Errorf("line %d is too long: %q", n+1, lines[n])
		}
		n++
	}
	if n == 0 || n > 10 || strings.Count(out, "WARN: ") != n {
		t.Errorf("%d WARN: lines come first, want 1 to 10 and all of them:\n%s", n, out)
	}
	at := 0
	for _, w := range want {
		for at < n && !strings.Contains(lines[at], w) {
			at++
		}
		if at == n {
			t.Fatalf("no %q, or not in this order, in the WARN: lines of:\n%s", w, out)
		}
	}
}

func TestQuadletWorstWarningsFirst(t *testing.T) {
	q := newQuadletHost(t, "")
	files := map[string]string{
		"web.container": ctr(d1, ""),
		"z.container":   ctr(d1, "Volume=/:/host\nPodmanArgs=--privileged\nAddCapability=NET_ADMIN\n"),
	}
	old := q.tree(map[string]string{"web.container": ctr(d1, "")})
	for i := range 15 {
		files[fmt.Sprintf("a%02d.container", i)] = ctr(d1, fmt.Sprintf("Volume=/srv/a%d:/a\nVolume=/opt/x/docker%d.sock:/s\nEnvironmentFile=/srv/env%d\n", i, i, i))
	}
	out, code := q.run("summary", map[string]string{"PULLGATE_TREE": q.tree(files), "PULLGATE_OLD_TREE": old})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	worstFirst(t, out, "bind mounts of the host: a00.container (/opt/x/docker0.sock)", "z.container: a bind mount of /", "z.container: PodmanArgs=",
		"z.container: AddCapability=NET_ADMIN", "bind mounts of the host: a00.container (/srv/a0)", "EnvironmentFile= of the host: a00.container (/srv/env0)")
	if !strings.Contains(out, " more\n") {
		t.Errorf("the joined lines do not count the rest:\n%s", out)
	}
}

func TestAnsibleWorstWarningsFirst(t *testing.T) {
	h := newAnsibleHost(t, "use_tree_config = true\n")
	files := map[string]string{"library/mymod.py": "x", "ansible.cfg": "[defaults]\n"}
	vars := ""
	for i := range 15 {
		files[fmt.Sprintf("a%02d/requirements.yml", i)] = "collections: []\n"
		vars += fmt.Sprintf("k%02d: \"{{ x }}\"\n", i)
	}
	files["group_vars/prod.yml"] = vars
	tr := h.tree(repo(files))
	// A name of the repo never starts a line of its own.
	if err := os.MkdirAll(filepath.Join(tr, "x\nWARN: fake", "library"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tr, "x\nWARN: fake", "library", "m.py"), "x", 0o644)
	out, code := h.run("summary", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": h.tree(repo(nil))})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	if !strings.Contains(out, "x?WARN: fake") || strings.Contains(out, "\nWARN: fake") {
		t.Errorf("a name of the repo made a line:\n%s", out)
	}
	out = strings.ReplaceAll(out, "x?WARN: fake", "x?fake")
	worstFirst(t, out, "ansible.cfg changed", "library/ changed", "vars with a Jinja expression, which runs as root at apply time: group_vars/prod.yml: k00", "(this recipe never runs ansible-galaxy): a00/requirements.yml")
}

func TestFluxWorstWarningsFirst(t *testing.T) {
	f := newFluxHost(t, "")
	doc := func(api, kind, name string) string {
		return "---\napiVersion: " + api + "\nkind: " + kind + "\nmetadata:\n  name: " + name + "\n"
	}
	built := deploy("web", "a")
	for i := range 15 {
		built += doc("apiextensions.k8s.io/v1", "CustomResourceDefinition", fmt.Sprintf("a%02d.example.com", i))
		built += doc("source.toolkit.fluxcd.io/v1", "GitRepository", fmt.Sprintf("a%02d", i)) + "  namespace: flux-system\nspec:\n  url: ssh://git.example.com/a\n"
	}
	built += doc("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", "z") +
		doc("v1", "Pod", "z") + "  namespace: example\nspec:\n  hostNetwork: true\n  containers:\n  - name: c\n    securityContext:\n      privileged: true\n"
	old := deploy("web", "a") + doc("v1", "Namespace", "legacy")
	out, code := f.run("summary", map[string]string{"PULLGATE_TREE": f.fluxTree("", built, nil), "PULLGATE_OLD_TREE": f.fluxTree("", old, nil)})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	worstFirst(t, out, "ClusterRoleBinding z (new)", "Pod example/z uses hostNetwork: true", "Pod example/z uses privileged: true", "Namespace legacy is removed",
		"CustomResourceDefinition (new): CustomResourceDefinition a00.example.com", "Flux objects (new): GitRepository flux-system/a00: url ssh://git.example.com/a")
}

func TestMigrateWorstWarningsFirst(t *testing.T) {
	h := newMigrateHost(t, "backup = \"none\"\n")
	files := map[string]string{"migrations/20261101120000_init.sql": "CREATE TABLE users (id int);"}
	old := h.tree(files)
	for i := range 15 {
		files[fmt.Sprintf("migrations/202611021200%02d_a.sql", i)] = "ALTER TABLE users RENAME COLUMN a TO b;\n"
		files[fmt.Sprintf("migrations/202611031200%02d_c.sql", i)] = "-- pullgate: contract\nSELECT 1;\n"
	}
	files["migrations/20261201120000_z.sql"] = "DROP TABLE users;\nCOPY t TO PROGRAM 'id';\n"
	out, code := h.run("summary", map[string]string{"PULLGATE_TREE": h.tree(files), "PULLGATE_OLD_TREE": old})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	worstFirst(t, out, "no backup before this migration", "20261201120000_z.sql: DROP", "20261201120000_z.sql: COPY (files or programs)",
		"RENAME: 20261102120000_a.sql", "contract steps, which remove what the old app may still use: 20261103120000_c.sql")
}
