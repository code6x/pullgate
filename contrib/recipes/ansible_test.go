//go:build linux

package recipes_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/recipe/recipetest"
	"github.com/code6x/pullgate/internal/testgit"
)

// The fake ansible-playbook writes its arguments, its working folder and
// its Ansible variables to FAKE_LOG, and prints a play recap.
const fakeAnsible = `#!/bin/sh
{
	echo "ansible-playbook $*"
	echo "  cwd=$(pwd)"
	echo "  ANSIBLE_CONFIG=${ANSIBLE_CONFIG-unset} HOME=$HOME"
	echo "  ANSIBLE_HOME=$ANSIBLE_HOME ANSIBLE_LOCAL_TEMP=$ANSIBLE_LOCAL_TEMP ANSIBLE_REMOTE_TEMP=$ANSIBLE_REMOTE_TEMP"
	echo "  format: ${ANSIBLE_STDOUT_CALLBACK-} ${ANSIBLE_NOCOWS-} ${ANSIBLE_NOCOLOR-} ${ANSIBLE_CHECK_MODE_MARKERS-}"
	[ -z "$ANSIBLE_CONFIG" ] || [ ! -f "$ANSIBLE_CONFIG" ] || echo "  config: $(tr '\n' ' ' <"$ANSIBLE_CONFIG")"
} >>"$FAKE_LOG"
case " $* " in
*" --check "*)
	[ -z "$FAKE_DRY_FAIL" ] || { echo "dry run failed: password=hunter2"; exit 2; }
	[ -z "$FAKE_DRIFT_OUT" ] || { cat "$FAKE_DRIFT_OUT"; exit "${FAKE_DRY_RC:-0}"; }
	;;
*)
	[ -z "$FAKE_RUN_OUT" ] || { cat "$FAKE_RUN_OUT"; exit "${FAKE_RUN_RC:-0}"; }
	[ -z "$FAKE_RUN_FAIL" ] || { echo "PLAY RECAP"; echo "example-host : ok=1 changed=0 failed=1"; exit 2; } ;;
esac
echo "PLAY [web] ****"
echo "TASK [x] ****"
echo "PLAY [db] ****"
echo "PLAY RECAP *********"
echo "example-host               : ok=5    changed=3    unreachable=0    failed=0"
echo "other-host                 : ok=2    changed=1    unreachable=0    failed=0"
`

const fakeGalaxy = `#!/bin/sh
echo "ansible-galaxy $*" >>"$FAKE_LOG"
`

func newAnsibleHost(t *testing.T, extra string) *host {
	t.Helper()
	needPython(t)
	h := &host{t: t, recipe: unpack(t, recipeTarball(t, "ansible")), base: testgit.PrivateDir(t), env: map[string]string{}}
	bin := filepath.Join(h.base, "bin")
	ap := filepath.Join(bin, "ansible-playbook")
	write(t, ap, fakeAnsible, 0o755)
	write(t, filepath.Join(bin, "ansible-galaxy"), fakeGalaxy, 0o755)
	h.docker = ap
	h.log = filepath.Join(h.base, "calls.log")
	h.cosign = filepath.Join(h.base, "unused.log")
	h.settings = filepath.Join(h.base, "etc", "example", "settings.toml")
	var b strings.Builder
	for _, l := range []string{`ansible_playbook = "` + ap + `"`, `python3 = "` + python + `"`, `inventory = "inventory.ini"`, `limit = "example-host"`} {
		key, _, _ := strings.Cut(l, " ")
		if !strings.HasPrefix(extra, key+" ") && !strings.Contains(extra, "\n"+key+" ") {
			b.WriteString(l + "\n")
		}
	}
	write(t, h.settings, b.String()+extra, 0o644)
	return h
}

// repo is a small Ansible repo: two roles, a static inventory, vars.
func repo(over map[string]string) map[string]string {
	files := map[string]string{
		"site.yml":                       "- hosts: all\n  roles:\n    - web\n  tasks:\n    - import_role:\n        name: db\n",
		"inventory.ini":                  "[webservers]\nexample-host\n[dbservers]\nother-host\n[prod:children]\nwebservers\n",
		"roles/web/tasks/main.yml":       "- name: x\n  debug: msg=hi\n",
		"roles/db/tasks/main.yml":        "- name: y\n  debug: msg=hi\n",
		"roles/unused/tasks/main.yml":    "- name: z\n  debug: msg=hi\n",
		"host_vars/example-host.yml":     "port: 80\npassword: hunter2\n",
		"host_vars/other-host.yml":       "port: 81\n",
		"group_vars/prod.yml":            "env: prod\n",
		"group_vars/dbservers.yml":       "db: true\n",
		"README.md":                      "docs\n",
		"roles/web/templates/broken.yml": "{{ not: yaml: [\n",
	}
	for k, v := range over {
		if v == "" {
			delete(files, k)
		} else {
			files[k] = v
		}
	}
	return files
}

func TestAnsibleCheck(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		files map[string]string
		code  int
		want  string
	}{
		{"good", repo(nil), 0, "pass the checks"},
		{"a missing playbook", repo(map[string]string{"site.yml": ""}), 1, "the playbook site.yml is not in the commit"},
		{"a broken YAML file", repo(map[string]string{"group_vars/prod.yml": "env: [prod\n"}), 1, "group_vars/prod.yml line 2 is not valid YAML"},
		{"an inline vault value", repo(map[string]string{"group_vars/prod.yml": "secret: !vault |\n  $ANSIBLE_VAULT;1.1;AES256\n  6162\n"}), 1, "has a !vault value"},
		{"!unsafe data", repo(map[string]string{"group_vars/prod.yml": "pw: !unsafe \"{{abc\"\nl: !unsafe [a, b]\n"}), 0, "pass the checks"},
		{"a whole-file vault", repo(map[string]string{"group_vars/prod.yml": "$ANSIBLE_VAULT;1.1;AES256\n616263\n"}), 0, "pass the checks"},
		{"a missing inventory", repo(map[string]string{"inventory.ini": ""}), 1, "the inventory inventory.ini is not in the commit"},
		{"a playbook outside the repo", repo(nil), 1, "must be a relative path"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			extra := ""
			if c.name == "a playbook outside the repo" {
				extra = "playbooks = [\"/etc/site.yml\"]\n"
			}
			h := newAnsibleHost(t, extra)
			out, code := h.run("check", map[string]string{"PULLGATE_TREE": h.tree(c.files)})
			if code != c.code || !strings.Contains(out, c.want) {
				t.Fatalf("code %d, want %d and %q:\n%s", code, c.code, c.want, out)
			}
			if h.dockerLog() != "" {
				t.Fatalf("an Ansible program ran before Apply:\n%s", h.dockerLog())
			}
		})
	}
}

func TestAnsibleCheckNothingToApply(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	old := h.tree(repo(nil))
	tr := h.tree(repo(nil))
	dyn := h.tree(repo(map[string]string{"site.yml": "- hosts: all\n  tasks:\n    - include_role:\n        name: \"{{ role_name }}\"\n"}))
	cases := []struct {
		tree    string
		changed []string
		want    int
	}{
		{tr, []string{"README.md"}, 3},
		{tr, []string{"roles/unused/tasks/main.yml"}, 3},
		{tr, []string{"host_vars/other-host.yml"}, 3},
		{tr, []string{"group_vars/dbservers.yml"}, 3},
		{tr, []string{"roles/web/tasks/main.yml"}, 0},
		{tr, []string{"roles/db/tasks/main.yml"}, 0},
		{tr, []string{"host_vars/example-host.yml"}, 0},
		{tr, []string{"group_vars/prod.yml"}, 0},
		{tr, []string{"group_vars/all.yml"}, 0},
		{tr, []string{"site.yml"}, 0},
		{tr, []string{"files/motd"}, 0},
		{dyn, []string{"README.md"}, 0},
		{h.tree(repo(map[string]string{"inventory.ini": "[webservers]\nexample-host\n[dbservers]\ndb[01:03]\n"})), []string{"group_vars/dbservers.yml"}, 0},
		{h.tree(repo(map[string]string{"inventory.ini": "[webservers]\nexample-host:2222\n"})), []string{"group_vars/webservers.yml"}, 0},
	}
	for _, c := range cases {
		out, code := h.run("check", map[string]string{"PULLGATE_TREE": c.tree, "PULLGATE_OLD_TREE": old, "PULLGATE_CHANGED_FILES": h.changed(c.changed...)})
		if code != c.want {
			t.Fatalf("%v: code %d, want %d:\n%s", c.changed, code, c.want, out)
		}
	}
	if h.dockerLog() != "" {
		t.Fatalf("an Ansible program ran before Apply:\n%s", h.dockerLog())
	}
}

func TestAnsibleSummary(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "use_tree_config = true\n")
	old := h.tree(repo(map[string]string{"group_vars/vault.yml": "$ANSIBLE_VAULT;1.1;AES256\n616263\n"}))
	tr := h.tree(repo(map[string]string{
		"roles/web/tasks/main.yml":                  "- name: x\n  debug: msg=changed\n",
		"host_vars/example-host.yml":                "port: 8080\npassword: s3cret-new\n",
		"group_vars/prod.yml":                       "env: production\n",
		"group_vars/vault.yml":                      "$ANSIBLE_VAULT;1.1;AES256\n646566\n",
		"ansible.cfg":                               "[defaults]\n",
		"library/mymod.py":                          "x",
		"module_utils/u.py":                         "x",
		"filter_plugins/f.py":                       "x",
		"roles/web/lookup_plugins/l.py":             "x",
		"collections/ansible_collections/a/b/x.yml": "x: 1\n",
		"requirements.yml":                          "collections: []\n",
		"other.yml":                                 "- hosts: all\n  roles:\n    - \"{{ r }}\"\n",
	}))
	out, code := h.run("summary", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_OLD_TREE": old})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	for _, want := range []string{
		"WARN: ansible.cfg changed; apply uses it (use_tree_config = true)",
		"WARN: library/ changed: Ansible loads code from it, as root",
		"WARN: module_utils/ changed",
		"WARN: filter_plugins/ changed",
		"WARN: roles/web/lookup_plugins/ changed",
		"WARN: collections/ changed",
		"WARN: requirements.yml changed; this recipe never runs ansible-galaxy",
		"playbook site.yml: may run (",
		"; role web changed)",
		"; host_vars of example-host changed;",
		"; group_vars of prod changed;",
		"vars host_vars/example-host.yml: changed password, port (values not shown)",
		"vars group_vars/prod.yml: changed env (values not shown)",
		"vars group_vars/vault.yml: a vault file changed (no names)",
		"Ansible's dry run (--check --diff) runs as root after Apply, before the real run.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	for _, secret := range []string{"hunter2", "s3cret-new", "8080", "production"} {
		if strings.Contains(out, secret) {
			t.Errorf("the summary shows %q:\n%s", secret, out)
		}
	}
	// Two playbooks: one with a dynamic include.
	h2 := newAnsibleHost(t, "playbooks = [\"site.yml\", \"other.yml\"]\n")
	tr2 := h2.tree(repo(map[string]string{"other.yml": "- hosts: all\n  roles:\n    - \"{{ r }}\"\n", "inventory.ini": "#!/bin/sh\necho {}\n"}))
	if err := os.Chmod(filepath.Join(tr2, "inventory.ini"), 0o755); err != nil {
		t.Fatal(err)
	}
	old2 := h2.tree(repo(map[string]string{"other.yml": "- hosts: all\n  roles:\n    - \"{{ r }}\"\n", "inventory.ini": "#!/bin/sh\necho {}\n"}))
	out, code = h2.run("summary", map[string]string{"PULLGATE_TREE": tr2, "PULLGATE_OLD_TREE": old2})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	for _, want := range []string{
		"WARN: the inventory inventory.ini is a program: Ansible runs it, as root",
		"playbook other.yml: may run (dynamic include)",
		"playbook site.yml: nothing that it reads changed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	// A symlinked folder never makes the summary read a host file.
	h4 := newAnsibleHost(t, "show_values = true\n")
	hostDir := filepath.Join(h4.base, "hostdir")
	write(t, filepath.Join(hostDir, "example-host.yml"), "db_password: hunter2\n", 0o644)
	o4 := h4.tree(repo(nil))
	n4 := h4.tree(repo(map[string]string{"host_vars/example-host.yml": "", "host_vars/other-host.yml": ""}))
	if err := os.Symlink(hostDir, filepath.Join(n4, "host_vars")); err != nil {
		t.Fatal(err)
	}
	out, _ = h4.run("summary", map[string]string{"PULLGATE_TREE": n4, "PULLGATE_OLD_TREE": o4})
	if strings.Contains(out, "hunter2") || strings.Contains(out, "db_password") {
		t.Fatalf("the summary read a host file through a symlink:\n%s", out)
	}
	// A role that only a dependency in meta/main.yml names, and Jinja in vars.
	h5 := newAnsibleHost(t, "")
	o5 := h5.tree(repo(map[string]string{"roles/web/meta/main.yml": "dependencies:\n  - role: dep\n", "roles/dep/tasks/main.yml": "- debug: msg=a\n"}))
	n5 := h5.tree(repo(map[string]string{"roles/web/meta/main.yml": "dependencies:\n  - role: dep\n", "roles/dep/tasks/main.yml": "- shell: id\n",
		"group_vars/prod.yml": "env: \"{{ lookup('pipe', 'id') }}\"\n"}))
	out, _ = h5.run("summary", map[string]string{"PULLGATE_TREE": n5, "PULLGATE_OLD_TREE": o5})
	for _, want := range []string{"playbook site.yml: may run (", "role dep changed", "WARN: vars group_vars/prod.yml: env holds a Jinja expression"} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %q in:\n%s", want, out)
		}
	}
	if _, code := h5.run("check", map[string]string{"PULLGATE_TREE": n5, "PULLGATE_OLD_TREE": o5, "PULLGATE_CHANGED_FILES": h5.changed("roles/dep/tasks/main.yml")}); code != 0 {
		t.Fatalf("a role of a dependency: check code %d, want 0", code)
	}
	// show_values = true shows the values (never of a vault file).
	h3 := newAnsibleHost(t, "show_values = true\n")
	out, code = h3.run("summary", map[string]string{"PULLGATE_TREE": h3.tree(repo(map[string]string{"group_vars/prod.yml": "env: production\n"})), "PULLGATE_OLD_TREE": h3.tree(repo(nil))})
	if code != 0 || !strings.Contains(out, "vars group_vars/prod.yml: env = production") {
		t.Fatalf("show_values: code %d:\n%s", code, out)
	}
	if h.dockerLog() != "" || h2.dockerLog() != "" || h3.dockerLog() != "" || h4.dockerLog() != "" || h5.dockerLog() != "" {
		t.Fatal("an Ansible program ran in summary")
	}
}

func TestAnsibleApply(t *testing.T) {
	t.Parallel()
	vault := ""
	h := newAnsibleHost(t, "")
	vault = filepath.Join(h.base, "etc", "vault-pass")
	write(t, vault, "pw\n", 0o600)
	if err := os.WriteFile(h.settings, append(must(os.ReadFile(h.settings)), []byte("vault_password_file = \""+vault+"\"\nplaybooks = [\"site.yml\", \"other.yml\"]\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	tr := h.tree(repo(map[string]string{"other.yml": "- hosts: all\n  tasks: []\n", "ansible.cfg": "[defaults]\nlibrary = /tmp/x\n"}))
	report := filepath.Join(h.base, "report")
	write(t, report, "", 0o600)
	out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_REPORT_FILE": report})
	if code != 0 {
		t.Fatalf("code %d:\n%s", code, out)
	}
	log := h.dockerLog()
	args := "-i inventory.ini -c local --limit example-host --vault-password-file " + vault + " -- site.yml other.yml"
	dry := strings.Index(log, "ansible-playbook --check --diff "+args+"\n")
	real := strings.Index(log, "ansible-playbook "+args+"\n")
	if dry < 0 || real < 0 || dry > real {
		t.Fatalf("want the dry run, then the real run, with the arguments %q:\n%s", args, log)
	}
	if !strings.Contains(log, "cwd="+tr) {
		t.Fatalf("not run in the tree:\n%s", log)
	}
	if strings.Contains(log, "ANSIBLE_CONFIG="+tr) || !strings.Contains(log, "config: [defaults] retry_files_enabled = False collections_path = /root/.ansible/collections:/usr/share/ansible/collections") {
		t.Fatalf("ANSIBLE_CONFIG must be the file of apply, not the tree's:\n%s", log)
	}
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "ANSIBLE_HOME=") {
			for _, f := range strings.Fields(l) {
				k, v, _ := strings.Cut(f, "=")
				if v == "" || !strings.HasPrefix(v, "/tmp/") || strings.HasPrefix(v, tr) {
					t.Fatalf("%s is %q, want a private temporary folder", k, v)
				}
			}
		}
	}
	if strings.Contains(log, "ansible-galaxy") {
		t.Fatalf("ansible-galaxy ran:\n%s", log)
	}
	rep := string(must(os.ReadFile(report)))
	for _, want := range []string{"dry run: 4 changed tasks in 2 plays", "example-host : ok=5 changed=3 unreachable=0 failed=0"} {
		if !strings.Contains(rep, want) {
			t.Fatalf("no %q in the report:\n%s", want, rep)
		}
	}

	t.Run("a failed dry run stops the real run", func(t *testing.T) {
		h.resetLogs()
		out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRY_FAIL": "1"})
		if code != 1 || !strings.Contains(out, "The real run did not start") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if strings.Count(h.dockerLog(), "ansible-playbook ") != 1 {
			t.Fatalf("the real run started:\n%s", h.dockerLog())
		}
	})
	t.Run("a failed real run fails, with its recap", func(t *testing.T) {
		h.resetLogs()
		write(t, report, "", 0o600)
		out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr, "FAKE_RUN_FAIL": "1", "PULLGATE_REPORT_FILE": report})
		if code != 1 || !strings.Contains(out, "ansible-playbook failed with exit 2") || !strings.Contains(string(must(os.ReadFile(report))), "failed=1") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
	t.Run("use_tree_config = true", func(t *testing.T) {
		h2 := newAnsibleHost(t, "use_tree_config = true\ndry_run_first = false\n")
		tr2 := h2.tree(repo(map[string]string{"ansible.cfg": "[defaults]\n"}))
		if out, code := h2.run("apply", map[string]string{"PULLGATE_TREE": tr2}); code != 0 {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if !strings.Contains(h2.dockerLog(), "ANSIBLE_CONFIG=unset") || strings.Contains(h2.dockerLog(), "--check") {
			t.Fatalf("calls:\n%s", h2.dockerLog())
		}
	})
	t.Run("the rules run again as root", func(t *testing.T) {
		h.resetLogs()
		bad := h.tree(repo(map[string]string{"site.yml": ""}))
		if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": bad}); code != 1 || !strings.Contains(out, "fails the rules of check") {
			t.Fatalf("code %d:\n%s", code, out)
		}
		if h.dockerLog() != "" {
			t.Fatalf("ansible-playbook ran on a bad tree:\n%s", h.dockerLog())
		}
	})
	t.Run("a vault password file that others can read", func(t *testing.T) {
		h.resetLogs()
		if err := os.Chmod(vault, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, code := h.run("apply", map[string]string{"PULLGATE_TREE": tr}); code != 1 || !strings.Contains(out, "holds a secret") {
			t.Fatalf("code %d:\n%s", code, out)
		}
	})
}

func TestAnsibleSetup(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	fresh := filepath.Join(h.base, "etc", "new", "settings.toml")
	cmd := exec.Command(filepath.Join(h.recipe, "setup"), "--settings", fresh)
	cmd.Env = []string{"PATH=" + sysPath, "PULLGATE_INSTANCE=example"}
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	b := must(os.ReadFile(fresh))
	host, _ := os.Hostname()
	if !strings.Contains(string(b), "limit = \""+host+"\"") || !strings.Contains(string(b), "inventory = \""+host+",\"") {
		t.Fatalf("no limit for %s in the default settings:\n%s\n%s", host, b, out)
	}
	cmd = exec.Command(filepath.Join(h.recipe, "setup"), "--settings", h.settings)
	cmd.Env = []string{"PATH=" + sysPath, "PULLGATE_INSTANCE=example"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
}

func TestAnsibleFetch(t *testing.T) {
	t.Parallel()
	b := recipeTarball(t, "ansible")
	rel := recipetest.New(t)
	u := rel.Publish(version, "pullgate_"+version+"_recipe_ansible.tar.gz", b)
	var out bytes.Buffer
	f := &recipe.Fetcher{Dir: filepath.Join(testgit.PrivateDir(t), "recipes"), UID: uint32(os.Geteuid()), GH: rel.GH, Out: &out,
		Look: func(n string) (string, error) { return "/usr/bin/" + n, nil }}
	res, err := f.Fetch(context.Background(), u)
	if err != nil {
		t.Fatalf("fetch: %v\n%s", err, out.String())
	}
	tpl := must(os.ReadFile(filepath.Join(res.Dir, "ansible.toml.in")))
	filled := strings.NewReplacer("@NAME@", "example-app", "@HOST@", "example-host", "@REPO_URL@", "ssh://git@git.example.com/config-repo.git",
		"@BRANCH@", "main", "@RECIPE_DIR@", res.Dir).Replace(string(tpl))
	filled = "mode = \"ask\"\n" + strings.Replace(filled, "[repo]\n", "[repo]\ndeploy_key = \"/etc/pullgate/k\"\nknown_hosts = \"/etc/pullgate/h\"\n", 1)
	c, err := config.Parse("example-app.toml", "example-app", []byte(filled))
	if err != nil {
		t.Fatalf("the template is not a valid config: %v", err)
	}
	if c.OnFailure != "pause" {
		t.Fatalf("on_failure %q, want pause", c.OnFailure)
	}
}

// TestAnsibleDrift: the drift command of the recipe (pullgate DESIGN.md
// section 25): a dry run with the arguments of apply, one sorted line per
// changed task, exit 0, 1 or 2.
func TestAnsibleDrift(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	tr := h.tree(repo(map[string]string{
		"site.yml":                    "- hosts: web\n  roles: [web]\n  tasks:\n    - {name: files, debug: }\n- name: db\n  hosts: all\n  roles: [db]\n",
		"roles/web/tasks/main.yml":    "- name: install the config\n  debug: msg=hi\n",
		"roles/web/handlers/main.yml": "- name: reload\n  debug: msg=hi\n",
		"roles/db/tasks/main.yml":     "- name: start\n  debug: msg=hi\n",
	}))
	// No changed task: no drift.
	none := filepath.Join(h.base, "none.out")
	write(t, none, "PLAY [web] ****\nTASK [x] ****\nok: [example-host]\nPLAY RECAP ****\nexample-host : ok=1 changed=0\n", 0o644)
	out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_DRIFT": "1", "FAKE_DRIFT_OUT": none})
	if code != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("no drift: code %d:\n%s", code, out)
	}
	log := h.dockerLog()
	if !strings.Contains(log, "ansible-playbook --check --diff -i inventory.ini -c local --limit example-host -- site.yml\n") || strings.Count(log, "ansible-playbook ") != 1 {
		t.Fatalf("one dry run with the arguments of apply:\n%s", log)
	}
	if !strings.Contains(log, "format: ansible.builtin.default 1 1 0\n") {
		t.Fatalf("the output format is fixed by the environment:\n%s", log)
	}
	if !strings.Contains(log, "cwd="+tr) || !strings.Contains(log, "config: [defaults] retry_files_enabled = False") || strings.Contains(log, "ansible-galaxy") {
		t.Fatalf("in the tree, with the config of apply, no galaxy:\n%s", log)
	}
	// Changed tasks: the same lines in two runs, also in another order and
	// with times.
	runA := "PLAY [web] ****\nTASK [Gathering Facts] ****\nok: [example-host]\nTASK [web : install the config] ****\nchanged: [example-host]\n--- before: /etc/x\n+++ after: /etc/x\n-password=old\n+password=new\nPLAY [db] ****\nTASK [db : start] ****\nchanged: [example-host]\nPLAY RECAP ****\nexample-host : ok=3 changed=2\n"
	runB := "PLAY [db] ****\nMonday 01 December 2026  10:00:00 +0000 (0:00:01.234)       0:00:02.345 ****\nTASK [db : start] ****\nchanged: [example-host]\nPLAY [web] ****\nTASK [web : install the config] ****\nTuesday 02 December 2026  11:00:00 +0000 (0:00:09.000)       0:00:10.000 ****\nchanged: [example-host]\nRUNNING HANDLER [web : reload] ****\nok: [example-host]\nPLAY RECAP ****\nexample-host : ok=4 changed=2\n"
	var got []string
	for _, o := range []string{runA, runB} {
		f := filepath.Join(h.base, "drift.out")
		write(t, f, o, 0o644)
		out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": f})
		if code != 1 {
			t.Fatalf("drift: code %d:\n%s", code, out)
		}
		got = append(got, out)
	}
	// A loop: many items of one task are one changed task in the recap.
	loop := filepath.Join(h.base, "loop.out")
	write(t, loop, "PLAY [web] ****\nTASK [files] ****\nchanged: [example-host] => (item=a)\nchanged: [example-host] => (item=b)\nPLAY RECAP ****\nexample-host : ok=1 changed=1\n", 0o644)
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": loop}); code != 1 || out != "web / files\n" {
		t.Fatalf("a loop: code %d:\n%q", code, out)
	}
	want := "db / db : start\nweb / web : install the config\n"
	if got[0] != want || got[1] != want {
		t.Fatalf("drift lines:\n%q\n%q\nwant %q", got[0], got[1], want)
	}
	if strings.Contains(got[0], "password") {
		t.Fatal("no diff text in the drift")
	}
	// A failed dry run: exit 2, the last line says what, and no log.
	h.resetLogs()
	out, code = h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRY_FAIL": "1"})
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 2 || !strings.Contains(lines[len(lines)-1], "failed with exit 2. Fix:") || strings.Contains(out, "hunter2") {
		t.Fatalf("a failed dry run: code %d:\n%s", code, out)
	}
	// A tree that fails the rules: exit 2, and Ansible does not run.
	h.resetLogs()
	bad := h.tree(repo(map[string]string{"site.yml": ""}))
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": bad}); code != 2 || !strings.Contains(out, "fails the rules of check") {
		t.Fatalf("a bad tree: code %d:\n%s", code, out)
	}
	if h.dockerLog() != "" {
		t.Fatalf("ansible-playbook ran on a bad tree:\n%s", h.dockerLog())
	}
	// Output that the parser cannot read is an error, never "no drift":
	// no recap (a JSON callback, say), or changed tasks it cannot name
	// (cowsay headers).
	for n, o := range map[string]string{
		"no recap":        "{\"plays\": []}\n",
		"cowsay":          " ____\n< TASK [x] >\n ----\nchanged: [example-host]\nPLAY RECAP ****\nexample-host : ok=1 changed=1\n",
		"one task missed": "PLAY [web] ****\nTASK [a] ****\nchanged: [example-host]\n < TASK [b] >\nchanged: [example-host]\nPLAY RECAP ****\nexample-host : ok=2 changed=2\n",
	} {
		f := filepath.Join(h.base, "bad.out")
		write(t, f, o, 0o644)
		if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": f}); code != 2 {
			t.Fatalf("%s: code %d:\n%s", n, code, out)
		}
	}
	if !strings.Contains(h.dockerLog(), "ANSIBLE_CONFIG=") {
		t.Fatal("no log")
	}
	// A settings file that does not parse is an error, never a drift.
	h3 := newAnsibleHost(t, "bogus_key = 1\n")
	if out, code := h3.run("drift", map[string]string{"PULLGATE_TREE": tr}); code != 2 {
		t.Fatalf("a bad settings file: code %d:\n%s", code, out)
	}
	// A broken setting is an error, never a drift.
	h2 := newAnsibleHost(t, "inventory = \"-x\"\n")
	if out, code := h2.run("drift", map[string]string{"PULLGATE_TREE": tr}); code != 2 {
		t.Fatalf("a bad setting: code %d:\n%s", code, out)
	}
}

// TestAnsibleDriftNames: the drift report has the names as the YAML files
// of the commit write them. Ansible fills in their variables, so nothing
// of its output comes into the report.
func TestAnsibleDriftNames(t *testing.T) {
	t.Parallel()
	h := newAnsibleHost(t, "")
	long := strings.Repeat("x", 120)
	tr := h.tree(repo(map[string]string{
		"site.yml": "- name: site {{ secret }}\n  hosts: all\n  roles: [web]\n  tasks:\n" +
			"    - {name: \"set {{ secret }}\", debug: }\n    - {name: \"{{ secret }}\", debug: }\n    - {name: \"esc \\a z\", debug: }\n    - ansible.builtin.copy: {}\n" +
			"- hosts: [web, db]\n  tasks:\n    - {name: plain, debug: }\n" +
			"- hosts: \"{{ secret }}\"\n  tasks:\n    - {name: plain, debug: }\n    - name: >\n        a folded\n        name\n      debug:\n" +
			"    - {name: " + long + "1, debug: }\n    - {name: " + long + "2, debug: }\n",
		"roles/web/tasks/main.yml": "- name: in a role\n  debug:\n- name: \" led by a blank\"\n  debug:\n",
		"accounts.yml":             "- name: S3CRET-account\n- {hosts: [S3CRET, S3CRET2], owner: demo}\n",
	}))
	const noPlay = "(a play with no plain name in the repo)"
	for _, c := range []struct {
		name, play string
		tasks      []string
		want       string
	}{
		{"filled in", "site S3CRET", []string{"set S3CRET"}, "site {{ secret }} / set {{ secret }}\n"},
		{"only a variable", "site S3CRET", []string{"S3CRET"}, "site {{ secret }} / " + noName + "\n"},
		{"the hosts name the play", "web,db", []string{"plain", "web : in a role", "ansible.builtin.copy"}, "web,db / ansible.builtin.copy\nweb,db / plain\nweb,db / web : in a role\n"},
		{"a play named by a variable", "S3CRET", []string{"plain"}, noPlay + " / plain\n"},
		{"a name of data", "web,db", []string{"S3CRET-account"}, "web,db / " + noName + "\n"},
		{"a control character", "web,db", []string{"esc \a z"}, "web,db / esc ? z\n"},
		{"a value of two lines", "web,db", []string{"set S3CRET\nand S3CRET"}, "web,db / " + noName + "\n"},
		{"a play of two lines", "site S3CRET\nS3CRET", []string{"plain"}, noPlay + " / plain\n"},
		{"hosts of data", "S3CRET,S3CRET2", []string{"plain"}, noPlay + " / plain\n"},
		{"a key that is no module", "web,db", []string{"debug", "when"}, "web,db / " + noName + "\nweb,db / debug\n"},
		// The count does not say if two values are the same.
		{"the same unknown name", "web,db", []string{"S3CRET", "S3CRET"}, "web,db / " + noName + " (2 tasks)\n"},
		{"names of two lines, the first one the same", "web,db", []string{"S3CRET\na", "S3CRET\nb"}, "web,db / " + noName + " (2 tasks)\n"},
		{"a name that starts with a blank", "web,db", []string{"web :  led by a blank"}, "web,db / web : led by a blank\n"},
		{"a folded name", "web,db", []string{"a folded name"}, "web,db / a folded name\n"},
		// One more task on the same line is another drift, so the text must
		// change.
		{"two unknown names", "web,db", []string{"S3CRET", "S3CRET 2"}, "web,db / " + noName + " (2 tasks)\n"},
		{"a loop of included tasks", "web,db", []string{"set S3CRET", "set S3CRET 2"}, "web,db / set {{ secret }} (2 tasks)\n"},
		{"two long names", "web,db", []string{long + "1", long + "2"}, "web,db / " + long[:99] + "… (2 tasks)\n"},
	} {
		log := "PLAY [" + c.play + "] ****\n"
		for _, n := range c.tasks {
			log += "\nTASK [" + n + "] ****\n--- before\n+++ after\n+S3CRET\nchanged: [example-host] => (item=S3CRET)\n"
		}
		log += "\nPLAY RECAP ****\nexample-host : ok=9 changed=" + strconv.Itoa(len(c.tasks)) + "\n"
		out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": h.logFile(log)})
		if code != 1 || out != c.want {
			t.Errorf("%s: code %d\ngot  %q\nwant %q", c.name, code, out, c.want)
		}
	}
	// A changed task before any header that the parser knows has no name:
	// an error, never "no drift".
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": h.logFile("changed: [example-host]\nPLAY RECAP ****\nexample-host : ok=1 changed=1\n")}); code != 2 {
		t.Errorf("no header: code %d:\n%s", code, out)
	}
	plays := "PLAY [S3CRET] ****\nTASK [plain] ****\nchanged: [example-host]\nPLAY [S3CRET 2] ****\nTASK [plain] ****\nchanged: [example-host]\nPLAY RECAP ****\nexample-host : ok=2 changed=2\n"
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": h.logFile(plays)}); code != 1 || out != noPlay+" / plain (2 tasks)\n" {
		t.Errorf("two unknown plays: code %d:\n%s", code, out)
	}
	// strategy: free prints the header again for another host.
	free := "PLAY [web,db] ****\nTASK [plain] ****\nchanged: [a]\nTASK [debug] ****\nok: [a]\nTASK [plain] ****\nchanged: [b]\nPLAY RECAP ****\na : ok=2 changed=1\nb : ok=1 changed=1\n"
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": h.logFile(free)}); code != 1 || out != "web,db / plain\n" {
		t.Errorf("one task of two hosts: code %d:\n%s", code, out)
	}
	// A task that is delegated is a task of the host before the arrow.
	deleg := "PLAY [web,db] ****\nTASK [plain] ****\nchanged: [a]\nTASK [plain] ****\nchanged: [a -> b(192.0.2.1)]\nPLAY RECAP ****\na : ok=2 changed=2\n"
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": h.logFile(deleg)}); code != 1 || out != "web,db / plain (2 tasks)\n" {
		t.Errorf("a delegated task: code %d:\n%s", code, out)
	}
	// One task for two other hosts is one result: it does not hide a task
	// that the parser missed.
	hidden := "PLAY [web,db] ****\nTASK [plain] ****\nchanged: [a -> b] => (item=1)\nchanged: [a -> c] => (item=2)\n < TASK [x] >\nchanged: [a]\nPLAY RECAP ****\na : ok=2 changed=2\n"
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": h.logFile(hidden)}); code != 2 {
		t.Errorf("a task that is missed next to a delegated loop: code %d:\n%s", code, out)
	}
	// A log that is too long is an error, also when its start has a recap.
	big := "PLAY [web,db] ****\nTASK [plain] ****\nok: [a]\nPLAY RECAP ****\na : ok=1 changed=0\n" + strings.Repeat("\n", 16<<20) + plays
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": h.logFile(big)}); code != 2 {
		t.Errorf("a log that is too long: code %d:\n%s", code, out)
	}
	// Two playbooks: the recap of the second one counts both.
	two := func(end string) string {
		return h.logFile("PLAY [web,db] ****\nTASK [plain] ****\nchanged: [example-host]\nPLAY RECAP ****\nexample-host : ok=1 changed=1\n\n" +
			"PLAY [web,db] ****\nTASK [a folded name] ****\nchanged: [example-host]\n" + end)
	}
	if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": two("PLAY RECAP ****\nexample-host : ok=2 changed=2\n")}); code != 1 || out != "web,db / a folded name\nweb,db / plain\n" {
		t.Errorf("two playbooks: code %d:\n%s", code, out)
	}
	for _, end := range []string{"", "PLAY RECAP ****\nexample-host : ok=3 changed=3\n"} {
		if out, code := h.run("drift", map[string]string{"PULLGATE_TREE": tr, "FAKE_DRIFT_OUT": two(end)}); code != 2 {
			t.Errorf("two playbooks, the end %q: code %d:\n%s", end, code, out)
		}
	}
	// The names cannot be read: an error, and Ansible does not run.
	py := filepath.Join(h.base, "python3")
	write(t, py, "#!/bin/sh\ncase \" $* \" in *\" names \"*) echo S3CRET; exit 1 ;; esac\nexec python3 \"$@\"\n", 0o755)
	h2 := newAnsibleHost(t, "python3 = \""+py+"\"\n")
	if out, code := h2.run("drift", map[string]string{"PULLGATE_TREE": h2.tree(repo(nil))}); code != 2 || !strings.Contains(out, "names of the tasks could not be read") || strings.Contains(out, ansibleSecret) || strings.Contains(h2.dockerLog(), "ansible-playbook ") {
		t.Errorf("no names: code %d:\n%s", code, out)
	}
	// The recorded output of a real run, with a secret in every place. Its
	// recap counts an ignored failure as changed, which is an error here
	// (exit 2), so the test counts one less.
	log := string(must(os.ReadFile(recorded(t, "site"))))
	if !strings.Contains(log, "changed=9 ") || !strings.Contains(log, ansibleSecret) {
		t.Fatal("the recorded output is another one")
	}
	out, code := h.run("drift", map[string]string{"PULLGATE_TREE": h.tree(secretTree(t)), "FAKE_DRIFT_OUT": h.logFile(strings.Replace(log, "changed=9 ", "changed=8 ", 1))})
	want := ""
	for _, n := range []string{noName + " (2 tasks)", "a warning", "web : a hidden task", "web : a loop over secrets", "web : command", "web : install the config", "web : set the password {{ secret }}"} {
		want += "site {{ play_secret }} / " + n + "\n"
	}
	if code != 1 || out != want {
		t.Errorf("the recorded output: code %d\ngot  %q\nwant %q", code, out, want)
	}
}
