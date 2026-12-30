# The ansible recipe

This recipe runs the Ansible playbooks of the repo on the host itself,
after the owner taps Apply. Before the tap it only reads the files as
data, and it says what it can: which playbooks may run, which vars
changed, and which code Ansible will load from the repo.

It is one of the recipes that pullgate ships (README "Recipes that
pullgate ships"): `pullgate_X.Y.Z_recipe_ansible.tar.gz` in each release.

## Set it up

```sh
pullgate bootstrap --recipe https://github.com/code6x/pullgate/releases/download/vX.Y.Z/pullgate_X.Y.Z_recipe_ansible.tar.gz \
    --instance example-host-config --repo git@git.example.com:example-org/config-repo.git
```

`setup` runs once, as root. It writes
`/etc/pullgate-recipes/NAME/settings.toml` with the defaults if there is
none, with `inventory = "HOST,"` and `limit = "HOST"` (the host name), so
`host_vars/HOST.yml` counts and `--limit` picks the host. It checks `ansible-playbook` and
PyYAML. PyYAML comes with ansible-core when Ansible is a package of the
system Python; else install it (Debian and Ubuntu: `apt install
python3-yaml`), or set `python3` to the Python of Ansible.

The template sets `on_failure = "pause"`: running an older playbook
again can do more harm than good. Fix a failed commit forward with a new
commit.

## The settings

`/etc/pullgate-recipes/NAME/settings.toml`. The same format and rules as
every recipe that pullgate ships: owned by root, mode 0644, no secret.

| key | default | what it does |
|---|---|---|
| `ansible_playbook`, `python3` | `/usr/bin/...` | the programs: absolute paths to files of root |
| `playbooks` | `["site.yml"]` | the playbooks, paths in the repo, run in this order |
| `inventory` | `"localhost,"` | a path in the repo, or a list of hosts with a comma |
| `limit` | the host name (written by `setup`) | `--limit`; empty: no limit. It must be in the inventory |
| `connection` | `"local"` | `-c` |
| `use_tree_config` | `false` | `true`: Ansible reads `ansible.cfg` of the repo. `false`: `apply` writes its own config |
| `vault_password_file` | | a file of root (mode 0600) with the vault password; only `apply` reads it |
| `dry_run_first` | `true` | run `ansible-playbook --check --diff` first, as root, after Apply |
| `show_values` | `false` | show the values of changed vars in the question (it goes to Telegram) |

## The question before the tap

`check` and `summary` run as the check user, **before** the tap. They
may read the repo only as data (pullgate's rule 3). That rules out every
Ansible program:

- `ansible-playbook --syntax-check`, `--list-tasks`, `--list-hosts`,
  `ansible-inventory` and `ansible-lint` all run code from the commit.
  They read `ansible.cfg` from the working folder, load plugins next to
  the playbook (`library/`, `module_utils/`, `filter_plugins/` and the
  other `*_plugins/` folders, `collections/`), run an inventory file that
  is a program, and fill in Jinja templates, where a lookup such as
  `pipe` runs a shell command. `ANSIBLE_CONFIG` does not stop the plugin
  folders.
- So none of them may run before Apply, as any user. A stronger sandbox
  does not change this: rule 3 is about **what** runs, not only
  **where**.

So this recipe reads the files with PyYAML's safe loader: no Jinja, no
Ansible code.

**check** refuses the commit (exit 1, the reason last) when a playbook of
the settings or the inventory file is missing, a path leaves the repo, a
YAML file does not parse (every `.yml` and `.yaml` file, except in
`templates/` and `files/` folders), or a file has a `!vault` value: only
whole-file vaults (`ansible-vault encrypt FILE`) are taken, so the
summary can name them. It exits 3 ("nothing to apply") only when every
changed file is clearly unrelated: a role that no playbook uses, the
`host_vars` of another host, the `group_vars` of a group that the host is
not in (read from a static inventory), or `*.md`, `docs/`, `.github/`,
`LICENSE`, `.gitignore`. A playbook with a dynamic include never gives
exit 3. When unsure, it does not exit 3.

**summary** shows:

- `WARN: ` lines first, the most important at the top (with more than 10,
  those of one kind are joined in one line), for code that Ansible loads
  from the repo at apply time, when it changed: `ansible.cfg` (with `use_tree_config =
  true`), `library/`, `module_utils/`, every `*_plugins/` folder (also in
  roles), `collections/`, `requirements.yml`; and an inventory file that
  is a program.
- Per playbook: "may run", with the reasons (the playbook, a role it
  lists, `host_vars` of the limit host, `group_vars` of its groups, other
  files), or "nothing that it reads changed". The roles come from
  `roles:`, and from `import_role` and `include_role` with a plain name
  (also `ansible.builtin.` and `ansible.legacy.`). A changed role counts
  as used when any YAML file outside the role names it (a play, a task
  file, or the `dependencies` of another role). A name with `{{`, or
  another dynamic include, makes it "may run (dynamic include)". A
  `limit` that is a pattern, or an inventory with host ranges or that is
  a program, makes every `host_vars` and `group_vars` file count. It
  errs on the side of "may run".
- Per vars file (`host_vars`, `group_vars`, `defaults` and `vars` of
  roles): the names of the changed keys. Values only with `show_values =
  true`. A vault file: its name only. A changed value with `{{` or `{%`
  gets a `WARN: ` line (with no value): Jinja runs as root at apply time.
  A path with a symlink on its way is never read.
- "Ansible's dry run (--check --diff) runs as root after Apply, before
  the real run." when `dry_run_first` is on.

## apply (root, after the tap)

1. The rules of `check` again, as root.
2. A private temporary folder: `HOME`, `ANSIBLE_HOME`,
   `ANSIBLE_LOCAL_TEMP` and `ANSIBLE_REMOTE_TEMP` point there. With
   `use_tree_config = false`, `ANSIBLE_CONFIG` is a file that `apply`
   writes, never `ansible.cfg` of the repo. It sets `collections_path`
   and `roles_path` to the usual places of root
   (`/root/.ansible/…`, `/usr/share/ansible/…`, `/etc/ansible/roles`).
   `/etc/ansible/ansible.cfg` is not read.
3. **The dry run** (`dry_run_first = true`): `ansible-playbook --check
   --diff` with the same arguments. Its output goes to the journal, and a
   count ("dry run: 4 changed tasks in 2 plays") to the report. Only its
   `PLAY` and `TASK` lines go to the journal: `--diff` can show the values
   of secrets. A failed
   dry run stops the apply: the real run does not start.
4. **The real run**: `ansible-playbook -i INVENTORY -c CONNECTION --limit
   LIMIT [--vault-password-file FILE] -- PLAYBOOK…`, in the repo. Never
   `ansible-galaxy install`: collections must be on the host or in the
   repo (a download at apply time is not pinned).
5. The host lines of the last play recap (at most 10) go to the report of
   the message, and no other line of the output.
6. **The summary** goes to `PULLGATE_SUMMARY_FILE` (pullgate shows it in
   the report and in `pullgate status`, and posts it with a sink that has
   `summary = true`): the counts of the play recap
   (`ok` includes the changed tasks, as Ansible counts; `failed` includes
   unreachable), and the names of the changed and the failed tasks, at
   most 20 each.

### What the summary never holds

Everything that Ansible prints can hold a secret: a diff, a message, the
arguments or the output of a command, the item of a loop. Also the
**name** of a task, because Ansible fills in its variables (`set the
password {{ pw }}`). So `apply` takes no text from the output:

- It reads the names from the YAML files of the commit, before a playbook
  runs, and writes a name only as it stands there: `set the password {{ pw
  }}`, with the braces. It reads them only from plays, from files in a
  `tasks/` or `handlers/` folder, and from task files that are included by
  a plain name: another list in the repo is data.
- The output of Ansible only says **which** of these names changed or
  failed. When that is not clear (the name is only a variable, the task is
  in a collection or a role of the host, two names fit), the summary says
  "(a task with no plain name in the repo)".
- One limit: when a name is only a variable, and its value is the same
  text as another name or module in the repo, the summary shows that text.
- A task with no name shows its module, such as `web : command`.
- A `no_log` task is there by its name only.
- A failure has its name and no reason. The reason is in the journal of
  the host. A rescued or ignored failure is not a failed task.
- After a failed dry run, `ok`, `changed` and `skipped` are 0, and the name
  of the failed task starts with "dry run: ".
- When Ansible stops with no recap (a syntax error, also in the second
  playbook), the counts are those of the results before it, `failed` is
  1, and the failed name is "(ansible-playbook stopped before its end)".
- With cowsay on the host, a task has no header that `apply` can read, so
  there may be no names, or no summary. `ANSIBLE_NOCOWS` stops it.

When `apply` cannot make the summary, it prints one line and goes on: the
summary never changes the result.

## Where a root dry run fits

- **Before the tap: never.** `--check --diff` is code of the commit, as
  root. pullgate has no "dry run first, then ask again" question: that
  would be a new kind of question in core, with two taps per commit.
- **After the tap, as the first step of `apply`** (above). An owner who
  wants more can stop when the dry run shows a change in a playbook that
  the summary did not list, and fix it forward. The recipe does not build
  this compare: it needs a plan that is specific to the repo.
- **On the applied commit, in a drift report**: the script `drift`
  (below). The applied commit is approved code, so its `--check --diff`
  as root is fine at any time. Any changed task is drift.

## drift

The config sets `drift = ["…/drift"]` (pullgate's drift report, README
"Drift report"). It runs only when you enable the timer:
`systemctl enable --now pullgate-drift@NAME.timer`. As root, on a fresh
tree of the **applied** commit only, in the read-only drift unit:

1. The rules of `check`.
2. `ansible-playbook --check --diff` with exactly the arguments of
   `apply` (`-i`, `-c`, `--limit`, `--vault-password-file`, `--
   PLAYBOOK…`), in the same private temporary folder and with the config
   of `apply`. Never `ansible-galaxy`.
3. Its output: one line `PLAY / TASK` per task that reported `changed`,
   sorted, with no duplicates. No times, no values and no diff text, so
   the same drift gives the same text, and no secret of `--diff` reaches
   Telegram.

The names of plays and tasks go to Telegram **as the repo writes them**,
as in the summary of an apply (above): `set the password {{ secret }}`
stays so, with no value. A name that is not in the repo, or that fits two
names of the repo, shows as `(a task with no plain name in the repo)`; a
play in the same way. So a task in a collection or in a role of the host
has no name in the report: run the dry run by hand to see it. A line that
stands for more than one task of a host says how many, for example `web /
install {{ pkg }} (2 tasks)`. When one of them is fixed and another one
changes at the same time, the text stays the same, and no new notice
comes. With `strategy: free` or `host_pinned`, more than one host and a
loop, the number can differ from run to run, and then the same drift gives
a new notice; there, the report of a drift may also miss a task that failed,
was ignored and reports `changed`.

Still, never put a secret variable in a `name:`: Ansible writes the filled
in name to its output, and `apply` writes that to the journal.

Exit 0: no changed task. Exit 1: drift (the lines above). Exit 2: an
error (the rules fail, a setting is wrong, `ansible-playbook` fails or is
cut off, or its output cannot be read or does not name each changed task,
for example an ignored failure that reports `changed`); the last line says
what and how to fix it. A task that always reports `changed` (for example a `command`
task without `changed_when`) is drift on every run: give it
a `changed_when:` that is true only on a real change. Never `check_mode: false`: that task would then run for real in the drift run.

## A fixed playbook and data in the repo

The other shape: a project ships its **own** recipe with a fixed playbook,
and the repo holds only data (vars). This recipe does not build that
shape, but the rules are these:

- The repo then holds only data, so `check` can check it fully: keys,
  types, allowed values.
- Values that the playbook gets as vars are filled in by Jinja at apply
  time, as root. A value like `{{ lookup('pipe', 'id') }}` in the data
  runs a command. So `check` must refuse `{{` and `{%` in data values, or
  the playbook must load them as `!unsafe`.

## Not in this recipe

`ansible-pull`; remote hosts (the recipe runs on the host itself);
installing collections or roles from Galaxy; a two-tap dry run; a compare
of the dry run with a plan.
