//go:build linux

package recipes_test

import (
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	t.Parallel()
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

// TestQuadletRanksWhatReachesTheHost: each of these comes before 20 mounts
// of a folder of the app, and not in one line with them.
func TestQuadletRanksWhatReachesTheHost(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	old := q.tree(map[string]string{"web.container": ctr(d1, "")})
	noise := ""
	for i := range 20 {
		noise += fmt.Sprintf("Volume=/srv/a%d:/a%d\nAddCapability=CHOWN\nMount=type=volume,source=v,destination=/v%d\n", i, i, i)
	}
	for _, c := range []struct{ line, want string }{
		{"Volume=/%S/containers:/x", "/%S/containers"},
		{"Mount=type=glob,src=/etc/*,destination=/h", "a bind mount of /etc/*"},
		{"Mount=type=glob,src=/*,destination=/h", "a bind mount of /*"},
		{`Mount="type=bind",src=/,destination=/h`, "Mount= that pullgate cannot read"},
		{`Mount=type=bind,"source=/",destination=/h`, "Mount= that pullgate cannot read"},
		{`Mount=type=bind,source="/",destination=/h`, "Mount= that pullgate cannot read"},
		{"Mount=type=bind,source=/srv/a,src=/,destination=/h", "Mount= that pullgate cannot read"},
		{"Mount=type=bind,source=etc,destination=/h", "Mount= that pullgate cannot read"},
		{"Mount=type=odd,source=/x,destination=/h", "Mount= of type odd"},
		{"Network=ns:/proc/1/ns/net", "Network=ns:/proc/1/ns/net"},
		{"UserNS=ns:/proc/1/ns/user", "UserNS=ns:/proc/1/ns/user"},
		{"AddCapability=CHOWN CAP_SYS_ADMIN", "AddCapability=CHOWN CAP_SYS_ADMIN"},
		{"AddCapability=all", "AddCapability=all"},
		{`AddCapability="SYS_ADMIN"`, `AddCapability="SYS_ADMIN"`},
		{"AddDevice=/dev/sda", "AddDevice=/dev/sda"},
		{"AddDevice=/dev/null:/dev/null /dev/sda", "AddDevice=/dev/null:/dev/null /dev/sda"},
	} {
		out, code := q.run("summary", map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, noise+c.line+"\n")}), "PULLGATE_OLD_TREE": old})
		if first, _, _ := strings.Cut(out, "\n"); code != 0 || !strings.HasPrefix(first, "WARN: ") || !strings.Contains(first, c.want) {
			t.Errorf("%s: code %d, the first line is %q", c.line, code, first)
		}
	}
	for _, c := range []struct{ dev, typ string }{{"/", "none"}, {"proc", "proc"}, {"overlay", "overlay"}, {`"/"`, "none"}, {"x#made-up:made-up-pass@ftp.example.com", "fuse"}, {"/srv/a", "overlay"}, {"etc", "tmpfs"}, {"//etc", "tmpfs"}} {
		vol := map[string]string{"web.container": ctr(d1, noise), "z.volume": "[Volume]\nDevice=" + c.dev + "\nType=" + c.typ + "\nOptions=bind\n"}
		out, code := q.run("summary", map[string]string{"PULLGATE_TREE": q.tree(vol), "PULLGATE_OLD_TREE": old})
		shown := c.dev
		if strings.ContainsAny(c.dev, `"@`) {
			shown = "(value not shown)"
		}
		if strings.Contains(out, "made-up") {
			t.Errorf("Device= of type %s shows its login", c.typ)
		}
		if first, _, _ := strings.Cut(out, "\n"); code != 0 || !strings.HasPrefix(first, "WARN: z.volume: Device="+shown+" ") {
			t.Errorf("Device=%s: code %d, the first line is %q", c.dev, code, first)
		}
	}
}

// TestJoinedLineKeepsItsCount: names that grow in the escape of root do not
// push the count out of the line, and many kinds do not make it slow.
func TestJoinedLineKeepsItsCount(t *testing.T) {
	q := newQuadletHost(t, "")
	vols := ""
	for i := range 20 {
		vols += fmt.Sprintf("Volume=/%s%d/docker.sock:/s%d\n", strings.Repeat("&", 40), i, i)
	}
	for i := range 40000 {
		vols += fmt.Sprintf("Mount=type=t%d\n", i)
	}
	start := time.Now()
	out, code := q.run("summary", map[string]string{"PULLGATE_TREE": q.tree(map[string]string{"web.container": ctr(d1, vols)}), "PULLGATE_OLD_TREE": q.tree(map[string]string{"web.container": ctr(d1, "")})})
	if d := time.Since(start); code != 0 || d > 30*time.Second {
		t.Fatalf("code %d after %s", code, d)
	}
	first, _, _ := strings.Cut(out, "\n")
	if !strings.HasSuffix(first, " more") || len(html.EscapeString(first)) > 206 {
		t.Errorf("%d characters after the escape: %q", len(html.EscapeString(first)), first)
	}
}

// TestMigrateBackupWarningIsNotPushedOut: a warning of the backup adapter
// comes before many harmless ones of the migrations.
func TestMigrateBackupWarningIsNotPushedOut(t *testing.T) {
	t.Parallel()
	h, _ := backupHost(t)
	h.env["TESTBACKUP_BUG"] = "preview-warn"
	files := map[string]string{"migrations/20261101120000_init.sql": "CREATE TABLE users (id int);"}
	old := h.tree(files)
	for i := range 15 {
		files[fmt.Sprintf("migrations/202611021200%02d_a.sql", i)] = "ALTER TABLE users RENAME COLUMN a TO b;\n"
	}
	out, code := h.run("summary", map[string]string{"PULLGATE_TREE": h.tree(files), "PULLGATE_OLD_TREE": old})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	worstFirst(t, out, "the backup leaves out one schema", "RENAME: 20261102120000_a.sql")
	if !strings.Contains(out, "\nbackup: a test-remote snapshot, before the migration\n") {
		t.Errorf("the preview line is lost:\n%s", out)
	}
}

// TestLongValueKeepsTheOtherWarnings: pullgate keeps 64 KiB of a summary.
func TestLongValueKeepsTheOtherWarnings(t *testing.T) {
	t.Parallel()
	q := newQuadletHost(t, "")
	files := map[string]string{"web.container": ctr(d1, ""), "a.volume": "[Volume]\nDevice=" + strings.Repeat("/", 65536) + "\n", "z.container": ctr(d1, "PodmanArgs=--privileged\n")}
	out, code := q.run("summary", map[string]string{"PULLGATE_TREE": q.tree(files), "PULLGATE_OLD_TREE": q.tree(map[string]string{"web.container": ctr(d1, "")})})
	if at := strings.Index(out, "z.container: PodmanArgs="); code != 0 || at < 0 || at > 4096 {
		t.Errorf("code %d, the warning is at %d", code, at)
	}
}

// TestSQLWarningNameWithAColon: a name cannot lift a harmless warning.
func TestSQLWarningNameWithAColon(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("python3", "-I", "-B", "-c", `import sys; sys.path.insert(0, "lib"); import sqlwarn, warnlines
print("\n".join(warnlines.warn_lines([sqlwarn.warning("%d: b.sql: RENAME" % i) for i in range(12)] + [sqlwarn.warning("odd %d: new text" % i) for i in range(12)] + [sqlwarn.warning("z.sql: DROP")])))`).CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err != nil || len(lines) != 3 || !strings.HasPrefix(lines[0], "WARN: other warnings of the adapter: odd 0: new text, ") || lines[1] != "WARN: z.sql: DROP" || !strings.HasPrefix(lines[2], "WARN: RENAME: 0: b.sql, ") {
		t.Errorf("%v:\n%s", err, out)
	}
}

func TestAnsibleWorstWarningsFirst(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	f := newFluxHost(t, "")
	doc := func(api, kind, name string) string {
		return "---\napiVersion: " + api + "\nkind: " + kind + "\nmetadata:\n  name: " + name + "\n"
	}
	built := deploy("web", "a")
	for i := range 15 {
		built += doc("apiextensions.k8s.io/v1", "CustomResourceDefinition", fmt.Sprintf("a%02d.example.com", i))
		built += doc("source.toolkit.fluxcd.io/v1", "GitRepository", fmt.Sprintf("a%02d-%s", i, strings.Repeat("n", 40))) + "  namespace: flux-system\nspec:\n  url: ssh://" + strings.Repeat("u", 120) + "@git.example.com/a\n"
	}
	built += doc("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", "z") +
		doc("v1", "Pod", "z") + "  namespace: example\nspec:\n  hostNetwork: true\n  containers:\n  - name: c\n    securityContext:\n      privileged: true\n"
	old := deploy("web", "a") + doc("v1", "Namespace", "legacy")
	out, code := f.run("summary", map[string]string{"PULLGATE_TREE": f.fluxTree("", built, nil), "PULLGATE_OLD_TREE": f.fluxTree("", old, nil)})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	worstFirst(t, out, "ClusterRoleBinding z (new)", "Pod example/z uses hostNetwork: true", "Pod example/z uses privileged: true", "Namespace legacy is removed",
		"Flux objects (new): url git.example.com/a of", "CustomResourceDefinition (new): CustomResourceDefinition a00.example.com")
}

// TestFluxShowsTheHost: a user or a long name before the real host of a url
// does not hide it, in a line of its own and in a joined one.
func TestFluxShowsTheHost(t *testing.T) {
	t.Parallel()
	f := newFluxHost(t, "")
	src := func(name, url string) string {
		return "---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: " + name + "\n  namespace: flux-system\nspec:\n  url: " + url + "\n"
	}
	old := f.fluxTree("", deploy("web", "a"), nil)
	for _, c := range []struct{ url, own, joined string }{
		{"https://git.example.com:" + strings.Repeat("a", 90) + "@other.example.org/x", "url https://other.example.org/x (with a user)", "url other.example.org/x of "},
		{"https://git.example.com/" + strings.Repeat("p", 35) + "/prod/" + strings.Repeat("q", 35), "/prod/", "url git.example.com/"},
		{"https://git.example.com." + strings.Repeat("a", 60) + ".other.example.org/x", ".other.example.org (", ".other.example.org/x of "},
	} {
		one := deploy("web", "a") + src("a", c.url)
		many := one
		for i := range 12 {
			many += src(fmt.Sprintf("b%02d", i), "https://git.example.com/b")
		}
		for built, want := range map[string]string{one: c.own, many: c.joined} {
			out, code := f.run("summary", map[string]string{"PULLGATE_TREE": f.fluxTree("", built, nil), "PULLGATE_OLD_TREE": old})
			if first, _, _ := strings.Cut(out, "\n"); code != 0 || !strings.Contains(first, want) {
				t.Errorf("code %d, no %q in %q", code, want, first)
			}
		}
	}
}

func TestMigrateWorstWarningsFirst(t *testing.T) {
	t.Parallel()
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
