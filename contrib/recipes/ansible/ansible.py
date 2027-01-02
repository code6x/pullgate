"""The data side of the ansible recipe of pullgate.

It reads the playbooks, roles, inventory and vars of the tree as plain
YAML (PyYAML safe_load) and never runs Ansible, Jinja or any code of the
tree. The shell scripts of the recipe call it; README.md of the recipe
says what each rule is for. Run it with python3 -I.

  ansible.py rules    --tree T --playbook P... --inventory I
  ansible.py relevant --tree T --playbook P... --inventory I --limit L --changed LIST  (exit 3: no)
  ansible.py summary  --tree T --old T --playbook P... --inventory I --limit L [--show-values] [--use-tree-config] [--dry-run-first]
  ansible.py recap    --log FILE [--dry-run]
  ansible.py names    --tree T [--no-time-limit]     (the names of the plays, tasks and roles, as JSON)
  ansible.py steps    --names FILE --log FILE --rc N --out FILE [--dry-run]   (PULLGATE_SUMMARY_FILE)
  ansible.py changed  --names FILE --log FILE        (the drift report; exit 10: drift, 2: an error)
"""

import argparse
import functools
import json
import os
import re
import signal
import stat
import sys

import yaml

sys.path.insert(0, os.path.join(os.path.dirname(os.path.realpath(__file__)), "lib"))
from warnlines import LABEL, ROOT, STRONG, one_line, warn_lines  # noqa: E402

MAX_FILE = 1 << 20
MAX_NODES = 200000
VAULT_HEADER = b"$ANSIBLE_VAULT;"
CODE_DIRS = ("library", "module_utils", "collections")
ROLE_KEYS = tuple(p + k for p in ("", "ansible.builtin.", "ansible.legacy.") for k in ("import_role", "include_role"))
INCLUDE_KEYS = tuple(p + k for p in ("", "ansible.builtin.", "ansible.legacy.")
                     for k in ("include_tasks", "import_tasks", "include_vars", "import_playbook", "include"))
PLAIN_LIMIT = re.compile(r"^[A-Za-z0-9._-]+$")
SKIP_DIRS = {"templates", "files", ".git"}
UNRELATED = re.compile(r"^(?:[^/]+\.md|LICENSE[^/]*|\.gitignore|docs/.*|\.github/.*)$")


class Refuse(Exception):
    """A rule of the recipe refuses the commit."""


class Loader(yaml.SafeLoader):
    """safe_load that names a !vault value instead of failing on it."""


class VaultValue(str):
    pass


def _vault(loader, node):
    return VaultValue("(vault)")


Loader.add_constructor("!vault", _vault)


def _unsafe(loader, node):
    # !unsafe: Ansible never fills it in with Jinja. For this recipe it is
    # plain data.
    if isinstance(node, yaml.ScalarNode):
        return loader.construct_scalar(node)
    if isinstance(node, yaml.SequenceNode):
        return loader.construct_sequence(node, deep=True)
    return loader.construct_mapping(node, deep=True)


Loader.add_constructor("!unsafe", _unsafe)


def in_tree(tree, rel, what):
    if not isinstance(rel, str) or rel == "" or rel.startswith("/") or "\0" in rel:
        raise Refuse("%s %r must be a relative path in the repo" % (what, rel))
    parts = [p for p in rel.split("/") if p not in ("", ".")]
    if ".." in parts:
        raise Refuse("%s %r holds \"..\"" % (what, rel))
    p = tree
    for part in parts:
        p = os.path.join(p, part)
        if os.path.islink(p):
            raise Refuse("%s %r is a symlink in the repo" % (what, rel))
    return p


def safe_path(tree, rel):
    """The path of rel in tree, or None when a part of it is a symlink or
    it is not a regular file: never follow a link out of the tree."""
    if not tree or not rel:
        return None
    p = tree
    for part in rel.split("/"):
        p = os.path.join(p, part)
        if os.path.islink(p):
            return None
    return p if os.path.isfile(p) else None


def read(path):
    st = os.lstat(path)
    if not stat.S_ISREG(st.st_mode):
        raise Refuse("%s is not a regular file" % path)
    if st.st_size > MAX_FILE:
        raise Refuse("%s is larger than 1 MiB" % path)
    with open(path, "rb") as f:
        return f.read(MAX_FILE + 1)


def count_nodes(v):
    n, stack = 0, [v]
    while stack:
        x = stack.pop()
        n += 1
        if n > MAX_NODES:
            raise Refuse("a YAML file has more than %d values" % MAX_NODES)
        if isinstance(x, dict):
            stack.extend(x.values())
        elif isinstance(x, list):
            stack.extend(x)


def load(path, rel):
    """The YAML data of a file, or the marker "vault" for a vault file."""
    data = read(path)
    if data.startswith(VAULT_HEADER):
        return "vault"
    try:
        docs = list(yaml.load_all(data, Loader=Loader))  # noqa: S506 - a SafeLoader
    except yaml.YAMLError as e:
        mark = getattr(e, "problem_mark", None)
        raise Refuse("%s%s is not valid YAML" % (rel, " line %d" % (mark.line + 1) if mark else ""))
    for d in docs:
        count_nodes(d)
    return docs[0] if len(docs) == 1 else docs


def yaml_files(tree):
    """Every .yml and .yaml file of the tree, except in templates/ and
    files/ folders (they are templates and plain files)."""
    out = []
    for dirpath, dirnames, filenames in os.walk(tree):
        dirnames[:] = [d for d in dirnames if d not in SKIP_DIRS and not os.path.islink(os.path.join(dirpath, d))]
        for f in filenames:
            if f.endswith((".yml", ".yaml")):
                out.append(os.path.relpath(os.path.join(dirpath, f), tree))
    return sorted(out)


def has_vault_tag(v):
    stack = [v]
    while stack:
        x = stack.pop()
        if isinstance(x, VaultValue):
            return True
        if isinstance(x, dict):
            stack.extend(x.values())
        elif isinstance(x, list):
            stack.extend(x)
    return False


def rules(tree, playbooks, inventory):
    if not playbooks:
        raise Refuse("no playbook; set playbooks in the settings")
    for pb in playbooks:
        p = in_tree(tree, pb, "the playbook")
        if not os.path.isfile(p):
            raise Refuse("the playbook %s is not in the commit. Fix: add it, or change playbooks in the settings" % pb)
    if "," not in inventory:
        p = in_tree(tree, inventory, "the inventory")
        if not os.path.exists(p):
            raise Refuse("the inventory %s is not in the commit. Fix: add it, or change inventory in the settings" % inventory)
    for rel in yaml_files(tree):
        p = os.path.join(tree, rel)
        if os.path.islink(p):
            continue
        d = load(p, rel)
        if d != "vault" and has_vault_tag(d):
            raise Refuse("%s has a !vault value; this recipe takes only whole-file vaults (ansible-vault encrypt FILE), so the summary can name them" % rel)


# --- what may run ---

def role_name(v):
    """A plain role name; a path names the role by its last part."""
    if isinstance(v, dict):
        v = v.get("role") or v.get("name")
    if not isinstance(v, str) or "{{" in v:
        return None
    return v.rstrip("/").rsplit("/", 1)[-1]


def role_mentioned(tree, role):
    """True when the name of the role is in any YAML file of the tree
    outside the role itself: a play, a task file, or the dependencies of
    another role. This errs on the side of "the role may run"."""
    word = re.compile(r"(?<![A-Za-z0-9_.-])" + re.escape(role) + r"(?![A-Za-z0-9_-])")
    own = os.path.join("roles", role) + "/"
    for rel in yaml_files(tree):
        if rel.startswith(own):
            continue
        p = safe_path(tree, rel)
        if not p:
            continue
        try:
            if word.search(read(p).decode("utf-8", "replace")):
                return True
        except (Refuse, OSError):
            return True
    return False


def walk_tasks(tasks, roles, dyn):
    for t in tasks or []:
        if not isinstance(t, dict):
            continue
        for k in ROLE_KEYS:
            if k in t:
                n = role_name(t[k])
                if n is None:
                    dyn.append("%s with a name that is not plain" % k)
                else:
                    roles.add(n)
        for k in INCLUDE_KEYS:
            if k in t:
                v = t[k]
                if isinstance(v, dict):
                    v = v.get("file") or v.get("_raw_params")
                if not isinstance(v, str) or "{{" in v:
                    dyn.append("%s with a name that is not plain" % k)
        for k in ("block", "rescue", "always"):
            if isinstance(t.get(k), list):
                walk_tasks(t[k], roles, dyn)


def playbook_roles(tree, pb, seen=None):
    """The roles that a playbook names, and the reasons it is dynamic."""
    seen = seen or set()
    roles, dyn = set(), []
    if pb in seen:
        return roles, dyn
    seen.add(pb)
    p = safe_path(tree, pb)
    if not p:
        return roles, ["the playbook is not a plain file of the repo"]
    try:
        doc = load(p, pb)
    except (Refuse, OSError):
        return roles, ["the playbook cannot be read"]
    for play in doc if isinstance(doc, list) else []:
        if not isinstance(play, dict):
            continue
        for k in ("import_playbook", "ansible.builtin.import_playbook"):
            if k in play:
                v = play[k]
                if not isinstance(v, str) or "{{" in v:
                    dyn.append("import_playbook with a name that is not plain")
                else:
                    sub = os.path.normpath(os.path.join(os.path.dirname(pb), v))
                    if sub.startswith("../") or sub.startswith("/") or not safe_path(tree, sub):
                        dyn.append("import_playbook of a file that is not in the repo")
                        continue
                    r, d = playbook_roles(tree, sub, seen)
                    roles |= r
                    dyn += d
        for r in play.get("roles") or []:
            n = role_name(r)
            if n is None:
                dyn.append("a role with a name that is not plain")
            else:
                roles.add(n)
        for k in ("pre_tasks", "tasks", "post_tasks", "handlers"):
            walk_tasks(play.get(k), roles, dyn)
    # The tasks of the roles can include more roles.
    for r in list(roles):
        for sub in ("tasks", "handlers"):
            d = os.path.join(tree, "roles", r, sub)
            if os.path.isdir(d):
                for f in sorted(os.listdir(d)):
                    if f.endswith((".yml", ".yaml")):
                        try:
                            t = load(os.path.join(d, f), f)
                        except (Refuse, OSError):
                            continue
                        more = set()
                        walk_tasks(t if isinstance(t, list) else [], more, dyn)
                        roles |= more
    return roles, dyn


def groups_of(tree, inventory, limit):
    """The groups of the limit host in a static inventory, or None for
    "all groups" (a program, a folder, or a file that cannot be read)."""
    if "," in inventory:
        return {"all", "ungrouped"}
    if not PLAIN_LIMIT.match(limit or ""):
        return None
    p = safe_path(tree, inventory)
    if not p or os.stat(p).st_mode & 0o111:
        return None
    try:
        text = read(p).decode("utf-8", "replace")
    except (Refuse, OSError):
        return None
    if re.search(r"(?<=[A-Za-z0-9_.-])\[[0-9a-z]+:[0-9a-z]+\]", text):
        return None  # host ranges: count every group
    if inventory.endswith((".yml", ".yaml")):
        try:
            doc = yaml.load(text, Loader=Loader)  # noqa: S506 - a SafeLoader
        except yaml.YAMLError:
            return None
        found = set()

        def visit(name, node, parents):
            if not isinstance(node, dict):
                return
            hosts = node.get("hosts") or {}
            if isinstance(hosts, dict) and limit in hosts:
                found.update(parents + [name])
            for child, sub in (node.get("children") or {}).items():
                visit(child, sub, parents + [name])
        for name, node in (doc or {}).items():
            visit(name, node, [])
        return found | {"all"}
    # INI: [group], [group:children]
    members, children, sec = {}, {}, None
    for line in text.splitlines():
        s = line.strip()
        if not s or s[0] in "#;":
            continue
        if s.startswith("[") and s.endswith("]"):
            sec = s[1:-1]
            continue
        name = s.split()[0]
        if re.match(r"^.+:[0-9]+$", name):
            name = name.rsplit(":", 1)[0]  # host:port
        if sec is None:
            members.setdefault("ungrouped", set()).add(name)
        elif sec.endswith(":children"):
            children.setdefault(sec[: -len(":children")], set()).add(name)
        elif not sec.endswith(":vars"):
            members.setdefault(sec, set()).add(name)
    found = {g for g, hs in members.items() if limit in hs}
    changed = True
    while changed:
        changed = False
        for g, kids in children.items():
            if g not in found and kids & found:
                found.add(g)
                changed = True
    return found | {"all"}


def under(path, prefix):
    return path == prefix or path.startswith(prefix + "/")


def var_owner(path):
    """("host_vars", NAME) or ("group_vars", NAME) for a vars path."""
    for kind in ("host_vars", "group_vars"):
        if under(path, kind) and path != kind:
            name = path[len(kind) + 1:].split("/", 1)[0]
            name = re.sub(r"\.(ya?ml|json)$", "", name)
            return kind, name
    return None, None


def reasons(tree, playbooks, inventory, limit, changed):
    """For each playbook: the list of reasons why it may run, and whether
    the change is related to the playbooks at all."""
    groups = groups_of(tree, inventory, limit)
    out = {}
    any_related = False
    for pb in playbooks:
        roles, dyn = playbook_roles(tree, pb)
        why = []
        if dyn:
            why.append("dynamic include")
        for c in changed:
            r = None
            kind, name = var_owner(c)
            if c == pb:
                r = "the playbook changed"
            elif under(c, "roles"):
                role = c.split("/")[1] if c.count("/") >= 1 else ""
                if role in roles or dyn or role_mentioned(tree, role):
                    r = "role %s changed" % role
            elif kind == "host_vars":
                if not PLAIN_LIMIT.match(limit or "") or name == limit:
                    r = "host_vars of %s changed" % name
            elif kind == "group_vars":
                if groups is None or name in groups:
                    r = "group_vars of %s changed" % name
            elif inventory != "" and "," not in inventory and under(c, inventory):
                r = "the inventory changed"
            elif UNRELATED.match(c):
                r = None
            else:
                r = "%s changed" % c
            if r and r not in why:
                why.append(r)
        if why and why != ["dynamic include"]:
            any_related = True
        if dyn:
            any_related = True
        out[pb] = why
    return out, any_related


def changed_list(path):
    with open(path, "rb") as f:
        return [os.path.normpath(n.decode("utf-8", "surrogateescape")) for n in f.read().split(b"\0") if n]


def changed_between(old, tree):
    """The paths that differ between two trees (for the summary, which
    has the trees)."""
    def files(t):
        out = {}
        if not t:
            return out
        for dirpath, dirnames, filenames in os.walk(t):
            dirnames[:] = [d for d in dirnames if d != ".git"]
            for f in filenames:
                p = os.path.join(dirpath, f)
                rel = os.path.relpath(p, t)
                try:
                    if os.path.islink(p):
                        out[rel] = b"link:" + os.readlink(p).encode()
                    else:
                        out[rel] = read(p)
                except (Refuse, OSError):
                    out[rel] = None
        return out
    a, b = files(old), files(tree)
    return sorted(k for k in set(a) | set(b) if a.get(k) != b.get(k))


def code_warnings(tree, changed, use_tree_config, inventory):
    """The warnings of code that Ansible loads: (rank, line, kind, item) for
    warn_lines."""
    out = []

    def program(path):
        out.append((ROOT, "the inventory %s is a program: Ansible runs it, as root" % path, "inventories that are programs, which Ansible runs as root", path))
    for c in changed:
        parts = c.split("/")
        if c == "ansible.cfg" and use_tree_config:
            w = "ansible.cfg changed; apply uses it (use_tree_config = true)"
            out.append((ROOT, w, w, c))
        if c == "requirements.yml" or c.endswith("/requirements.yml"):
            out.append((LABEL, "%s changed; this recipe never runs ansible-galaxy, so collections must be on the host or in the repo" % c,
                        "changed requirements.yml files (this recipe never runs ansible-galaxy)", c))
        for i, p in enumerate(parts[:-1]):
            if p in CODE_DIRS or p.endswith("_plugins"):
                d = "/".join(parts[: i + 1]) + "/"
                out.append((ROOT, "%s changed: Ansible loads code from it, as root" % d, "changed folders from which Ansible loads code, as root", d))
                break
    if "," not in inventory:
        p = os.path.join(tree, inventory)
        if os.path.isfile(p) and not os.path.islink(p) and os.stat(p).st_mode & 0o111:
            program(inventory)
        elif os.path.isdir(p):
            for dirpath, _, filenames in os.walk(p):
                for f in filenames:
                    st = os.lstat(os.path.join(dirpath, f))
                    if stat.S_ISREG(st.st_mode) and st.st_mode & 0o111:
                        program(os.path.relpath(os.path.join(dirpath, f), tree))
    return out


def flat(v, prefix=""):
    out = {}
    if isinstance(v, dict):
        for k, x in v.items():
            out["%s%s" % (prefix, k)] = x
    return out


def short_value(v):
    s = repr(v) if not isinstance(v, str) else v
    s = s.replace("\n", " ")
    return s if len(s) <= 60 else s[:57] + "..."


def has_jinja(v):
    stack = [v]
    while stack:
        x = stack.pop()
        if isinstance(x, str) and ("{{" in x or "{%" in x):
            return True
        if isinstance(x, dict):
            stack.extend(x.values())
        elif isinstance(x, list):
            stack.extend(x)
    return False


def var_changes(old, tree, changed, show_values):
    lines, warn = [], []
    for c in changed:
        kind, _ = var_owner(c)
        is_role_vars = under(c, "roles") and len(c.split("/")) >= 3 and c.split("/")[2] in ("defaults", "vars")
        last = c.rsplit("/", 1)[-1]
        if not (kind or is_role_vars) or ("." in last and not last.endswith((".yml", ".yaml", ".json"))):
            continue

        def get(t):
            p = safe_path(t, c)
            if not p:
                return None
            try:
                return load(p, c)
            except (Refuse, OSError):
                return None
        n, o = get(tree), get(old)
        if n == "vault" or o == "vault":
            lines.append("vars %s: a vault file changed (no names)" % c)
            continue
        nf, of = flat(n), flat(o)
        keys = sorted(k for k in set(nf) | set(of) if nf.get(k) != of.get(k))
        for k in keys:
            if k in nf and has_jinja(nf[k]):
                warn.append((STRONG, "vars %s: %s holds a Jinja expression ({{ or {%%}); it runs as root at apply time" % (c, k),
                             "vars with a Jinja expression, which runs as root at apply time", "%s: %s" % (c, k)))
        if not keys:
            if n is None and o is not None:
                lines.append("vars %s: removed" % c)
            continue
        if show_values:
            parts = []
            for k in keys:
                if isinstance(nf.get(k), VaultValue) or isinstance(of.get(k), VaultValue):
                    parts.append("%s (vault)" % k)
                elif k not in nf:
                    parts.append("%s removed" % k)
                else:
                    parts.append("%s = %s" % (k, short_value(nf.get(k))))
            lines.append("vars %s: %s" % (c, "; ".join(parts)))
        else:
            lines.append("vars %s: changed %s (values not shown)" % (c, ", ".join(keys)))
    return lines, warn


def summary(old, tree, playbooks, inventory, limit, show_values, use_tree_config, dry_run_first, changed_file=None):
    if changed_file:
        changed = changed_list(changed_file)
    else:
        changed = changed_between(old, tree) if old else changed_between("", tree)
    warn = code_warnings(tree, changed, use_tree_config, inventory)
    why, _ = reasons(tree, playbooks, inventory, limit, changed)
    vlines, vwarn = var_changes(old, tree, changed, show_values)
    for w in warn_lines(warn + vwarn):
        print(w)
    # A file name of the repo never starts a line of its own.
    for pb in playbooks:
        if why[pb]:
            print(one_line("playbook %s: may run (%s)" % (pb, "; ".join(why[pb]))))
        else:
            print(one_line("playbook %s: nothing that it reads changed" % pb))
    for line in vlines:
        print(one_line(line))
    if dry_run_first:
        print("Ansible's dry run (--check --diff) runs as root after Apply, before the real run.")


def recap(log, dry_run):
    """The host lines of the last PLAY RECAP, built again from their counts,
    and for a dry run the count of changed tasks. Ansible prints a recap
    after each playbook, and the last one counts all before it. No other
    line of the log is written: it could hold a value."""
    out, inside, changed, plays = [], False, 0, 0
    with open(log, encoding="utf-8", errors="replace") as f:
        for line in f:
            line = COLOUR.sub("", line)
            if line.startswith("PLAY ["):
                plays += 1
            if line.startswith("PLAY RECAP"):
                out, inside, changed = [], True, 0
                continue
            if line.startswith(("PLAY [", "TASK [", "RUNNING HANDLER [")):
                # The next playbook: only its own recap ends the run.
                out, inside, changed = [], False, 0
            m = RECAP_HOST.match(line) if inside else None
            if m:
                out.append(m.group(1) + " : " + " ".join(re.findall(r"[a-z]+=\d+", m.group(2))))
                changed += int(re.search(r"\bchanged=(\d+)", m.group(2)).group(1))
    if dry_run:
        print("dry run: %d changed tasks in %d plays" % (changed, plays))
    else:
        for line in out[-10:]:
            print(line)


def changed_tasks(names, log):
    """The drift of a dry run on the applied commit: one line "PLAY / TASK"
    per task that reported "changed", with the names as the repo writes
    them (see below, "the names of an Ansible run"), sorted and with no
    duplicates. A line that stands for more than one task says how many:
    else one more of them would give the same text, and pullgate would not
    tell the owner. No times, no values and no diff text, so the same drift
    gives the same text."""
    known = read_names(names)
    with open(log, "rb") as f:
        text = f.read(MAX_LOG + 1)
    if len(text) > MAX_LOG:
        return 2  # a cut log could miss a change
    text = text.decode("utf-8", "replace")
    head = re.compile(r"^(?:PLAY|TASK|RUNNING HANDLER) \[(.*)\] *\**\s*$")
    # out: for each line the headers of the plays and tasks it stands for,
    # and for these the hosts with the numbers of the headers they changed at.
    play, play_header, task, header, out = NO_PLAY, "", "", "", {}
    recap, total = False, 0
    # (header number, host) of each changed result: the recap counts one
    # per task and host, also for a loop with many items.
    n, results = 0, set()
    for line in text.splitlines():
        if line.startswith("PLAY RECAP"):
            # One comes after each playbook, and counts all before it.
            recap, total = True, 0
            continue
        if line.startswith(("PLAY [", "TASK [", "RUNNING HANDLER [")):
            # The next playbook: only its own recap ends the run.
            recap = False
            n += 1
            m = head.match(line)
            header = m.group(1) if m else line
            if line.startswith("PLAY ["):
                play, play_header, task = play_name(header, known) if m else NO_PLAY, header, ""
            else:
                task = repo_name(header, known) if m else NO_NAME
            continue
        if recap:
            m = re.search(r"\bchanged=(\d+)", line)
            if m:
                total += int(m.group(1))
            continue
        if line.startswith("changed: [") and task:
            # "[a -> b]" is a task of a, delegated to b.
            host = line[len("changed: ["):].split("]", 1)[0].split(" -> ", 1)[0]
            tasks = out.setdefault("%s / %s" % (plain_name(play), plain_name(task)), {})
            tasks.setdefault((play_header, header), {}).setdefault(host, set()).add(n)
            results.add((n, host))
    # The recap checks the parser: no recap, or changed tasks in the recap
    # that the parser did not name, is an error, never "no drift".
    if not recap or len(results) < total:
        return 2
    for line, tasks in sorted(out.items()):
        # A host runs a task once, but Ansible can print its header again for
        # another host (strategy: free). So the same header counts as often
        # as one host changed at it. This is the same on each run, but not
        # for a loop with strategy: free and more than one host: the header
        # can come again between two items.
        count = sum(max(map(len, hosts.values())) for hosts in tasks.values())
        print(line + (" (%d tasks)" % count if count > 1 else ""))
    return 10 if out else 0


# --- the names of an Ansible run ---
#
# Everything that Ansible prints can hold a secret: a diff, a message, the
# item of a loop, and also the name of a play or a task, because Ansible
# fills in its variables. So no text of the log goes into the summary of an
# apply (PULLGATE_SUMMARY_FILE) or into the drift report. They hold only
# numbers of the play recap, fixed texts of this file, and names as they
# stand in the YAML files of the commit, read before the playbooks run.

NO_NAME = "(a task with no plain name in the repo)"
NO_PLAY = "(a play with no plain name in the repo)"
STOPPED = "(ansible-playbook stopped before its end)"
FACTS = "Gathering Facts"
MAX_STEPS = 20
MAX_NAME = 100
MAX_COUNT = 1000000
MAX_SUMMARY = 4096
MAX_RAW = 300  # a longer name in the repo is not taken
MAX_LOG = 16 << 20
MAX_NAMES = 5000
SUMMARY_SECONDS = 10
PLAY_TASKS = ("pre_tasks", "tasks", "post_tasks", "handlers")
BLOCK_TASKS = ("block", "rescue", "always")
RECAP_HOST = re.compile(r"^(\S+)\s+:((?:\s+(?:ok|changed|unreachable|failed|skipped|rescued|ignored)=\d{1,9}){3,7})\s*$")
COLOUR = re.compile(r"\x1b\[[0-9;]*m")
# The keys of a task that are not its module.
TASK_KEYS = frozenset("""action any_errors_fatal args async become become_exe become_flags become_method become_user
    changed_when check_mode collections connection debugger delay delegate_facts delegate_to diff environment
    failed_when ignore_errors ignore_unreachable listen local_action loop loop_control module_defaults name no_log
    notify poll port register remote_user retries run_once tags throttle timeout until vars when
    block rescue always""".split())
MODULE = re.compile(r"^[a-z0-9_]+(\.[a-z0-9_]+)*$")
# Characters that show as nothing, but are printable for Python; pullgate
# refuses a name with one (a test compares them all with message.Clean).
BLANK = re.compile("[\u034f\u115f\u1160\u17b4\u17b5\u3164\uffa0\u2800\u180b-\u180f\ufe00-\ufe0f\U0001d159\U000e0100-\U000e01ef]")


def task_names(tree):
    """The names of the plays (Ansible names a play with no name by its
    hosts) and of the tasks as written, the keys of the tasks (Ansible
    names a task with no name by its module), and the names of the roles.
    Only from plays (a mapping with hosts and tasks or roles), files in a tasks/ or handlers/
    folder, and files that a task includes by a plain name: any other list
    of the repo is data, and its names are not names of tasks."""
    names, modules, roles, plays, docs, included = set(), set(), set(), set(), {}, set()

    def walk(rel, tasks):
        for t in tasks if isinstance(tasks, list) else []:
            if not isinstance(t, dict):
                continue
            n = t.get("name")
            if isinstance(n, str) and not isinstance(n, VaultValue) and n.strip() and len(n) <= MAX_RAW and len(names) < MAX_NAMES:
                names.add(n.strip())  # as Ansible prints it
            modules.update(k for k in t if isinstance(k, str) and MODULE.match(k) and k not in TASK_KEYS and not k.startswith("with_"))
            for k in INCLUDE_KEYS:
                v = t.get(k)
                if isinstance(v, dict):
                    v = v.get("file") or v.get("_raw_params")
                if isinstance(v, str) and "{{" not in v and not k.endswith(("vars", "playbook")):
                    # Relative to the file, or to a playbook in the top folder.
                    included.update(os.path.normpath(os.path.join(d, v.split()[0])) for d in (os.path.dirname(rel), "") if v.split())
            for k in BLOCK_TASKS:
                walk(rel, t.get(k))
    for rel in yaml_files(tree):
        parts = rel.split("/")
        for i, p in enumerate(parts[:-2]):
            if p == "roles":
                roles.update("/".join(parts[i + 1:j]) for j in range(i + 2, len(parts)))
        p = safe_path(tree, rel)
        try:
            docs[rel] = load(p, rel) if p else None
        except (Refuse, OSError):
            continue
        if "tasks" in parts[:-1] or "handlers" in parts[:-1]:
            included.add(rel)
        for play in docs[rel] if isinstance(docs[rel], list) else []:
            if isinstance(play, dict) and "hosts" in play and any(k in play for k in PLAY_TASKS + ("roles",)):
                n = play.get("name") or play["hosts"]
                if isinstance(n, list) and all(isinstance(h, str) and not isinstance(h, VaultValue) for h in n):
                    n = ",".join(n)
                if isinstance(n, str) and not isinstance(n, VaultValue) and len(n) <= MAX_RAW and len(plays) < MAX_NAMES:
                    plays.add(n.strip())
                for k in PLAY_TASKS:
                    walk(rel, play.get(k))
    done = set()
    while included - done:
        rel = min(included - done)
        done.add(rel)
        walk(rel, docs.get(rel))
    return {"names": sorted(names), "modules": sorted(modules), "roles": sorted(roles), "plays": sorted(plays)}


def read_names(path):
    """What task_names gave, from the file that "names" wrote."""
    with open(path, encoding="utf-8") as f:
        return {k: set(v) for k, v in json.load(f).items()}


@functools.lru_cache(maxsize=None)
def literals(raw):
    """The text around each {{ }} of a name; None when it has none, or when
    this code cannot compare it."""
    if "{{" not in raw or "{%" in raw or "{#" in raw:
        return None
    lit = re.split(r"\{\{.*?\}\}", raw, flags=re.S)
    return lit if len(lit) > 1 and re.search(r"\w", "".join(lit)) else None


def fits(raw, text):
    """True when text can be raw with its {{ }} filled in."""
    lit = literals(raw)
    if lit is None:
        return False
    first, last = lit[0], lit[-1]
    if len(text) < len(first) + len(last) or not text.startswith(first) or not text.endswith(last):
        return False
    pos, end = len(first), len(text) - len(last)
    for part in lit[1:-1]:
        i = text.find(part, pos, end)
        if i < 0:
            return False
        pos = i + len(part)
    return True


def repo_name(header, known):
    """The name of a task as the repo writes it, for the name that Ansible
    printed; NO_NAME when it is not clear which one it is."""
    role, sep, rest = header.partition(" : ")
    tries = [("", header)]
    if sep and role in known["roles"]:
        tries.append((role + sep, rest.strip()))
    found = {prefix + raw for prefix, text in tries for raw in known["names"] if fits(raw, text)}
    for prefix, text in tries:
        if text == FACTS or text in known["modules"] or (text in known["names"] and "{{" not in text and "{%" not in text):
            found.add(prefix + text)
    return found.pop() if len(found) == 1 else NO_NAME


def play_name(header, known):
    """The name of a play as the repo writes it, as repo_name."""
    found = {raw for raw in known["plays"] if fits(raw, header)}
    if header in known["plays"] and "{{" not in header and "{%" not in header:
        found.add(header)
    return found.pop() if len(found) == 1 else NO_PLAY


def plain_name(name):
    """One line of plain text that pullgate takes as a name."""
    name = BLANK.sub("?", " ".join(name.split()))
    name = "".join(c if c.isprintable() and c != "\ufffd" else "?" for c in name) or NO_NAME
    return name if len(name) <= MAX_NAME else name[:MAX_NAME - 1] + "\u2026"


def read_run(log, known):
    """The counts of the last play recap, the names of the changed and the
    failed tasks, and True when that recap is the end of the run. Without
    one, the counts are those of the results that Ansible printed."""
    head = re.compile(r"^(?:TASK|RUNNING HANDLER) \[(.*)\] \**\s*$")
    result = re.compile(r"^(ok|changed|skipping|fatal|failed): \[([^\]\s]+)")
    line_re = re.compile(r"^(\S+)\s+: ok=(\d+)\s+changed=(\d+)\s+unreachable=(\d+)\s+failed=(\d+)(?:\s+skipped=(\d+))?")
    name, n, changed, failures, counts, bad = NO_NAME, 0, [], {}, None, {}
    in_recap, last_host, seen = False, None, {}
    results = {"ok": set(), "changed": set(), "skipping": set()}
    with open(log, encoding="utf-8", errors="replace") as f:
        for line in f:
            line = COLOUR.sub("", line)
            if line.startswith("PLAY ["):
                # The next playbook: only its own recap ends the run.
                in_recap, counts, bad = False, None, {}
            if line.startswith(("TASK [", "RUNNING HANDLER [")):
                m = head.match(line)
                n += 1
                in_recap, last_host, name = False, None, NO_NAME
                if m:
                    if m.group(1) not in seen:
                        seen[m.group(1)] = repo_name(m.group(1), known)
                    name = seen[m.group(1)]
                continue
            if line.startswith("PLAY RECAP"):
                # One comes after each playbook, and counts all before it.
                in_recap = True
                counts, bad = {"ok": 0, "changed": 0, "failed": 0, "skipped": 0}, {}
                continue
            if in_recap:
                m = line_re.match(line)
                if m:
                    ok, ch, unreachable, failed, skipped = (int(x or 0) for x in m.groups()[1:])
                    for k, v in (("ok", ok), ("changed", ch), ("failed", failed + unreachable), ("skipped", skipped)):
                        counts[k] = min(counts[k] + v, MAX_COUNT)
                    bad[m.group(1)] = failed + unreachable
                continue
            if line.startswith("...ignoring"):
                # It belongs to the result before it.
                if failures.get(last_host) and failures[last_host][-1][0] == n:
                    failures[last_host].pop()
                continue
            m = result.match(line)
            if not m:
                continue
            if m.group(1) in results:
                results[m.group(1)].add((n, m.group(2)))
                if m.group(1) == "changed":
                    changed.append((n, m.group(2), name))
            else:
                last_host = m.group(2)
                tasks = failures.setdefault(last_host, [])
                if not tasks or tasks[-1][0] != n:
                    tasks.append((n, name))
    ended = bool(bad)  # a recap with no host is not one that this code knows
    if not ended:
        # As in a recap, ok holds the changed tasks too.
        counts = {"ok": len(results["ok"] | results["changed"]), "changed": len(results["changed"]),
                  "failed": 0, "skipped": len(results["skipping"])}
        counts = {k: min(v, MAX_COUNT) for k, v in counts.items()}
    # A loop with a changed item and a failed one is a failed task.
    lost = {(k, host) for host, tasks in failures.items() for k, _ in tasks}
    changed = [t for k, host, t in changed if (k, host) not in lost]
    # A rescued failure is not a failure of the run. The recap says how
    # many are: they are the last ones of the host.
    failed = []
    for host, tasks in failures.items():
        if bad.get(host, 0) > 0:
            failed += tasks[-bad[host]:]
    return counts, changed, [t for _, t in sorted(failed)], ended


def steps(names, log, rc, dry_run, dest):
    counts, changed, failed, ended = read_run(log, read_names(names))
    if not ended and rc == 0:
        return 1  # not the output that this code knows: no summary
    if rc != 0 and counts["failed"] == 0:
        counts["failed"], failed = 1, [STOPPED]
    if dry_run:
        # The real run did not start: nothing changed.
        counts.update(ok=0, changed=0, skipped=0)
        changed, failed = [], ["dry run: " + t for t in failed]
    out = {"version": 1}
    out.update(counts)
    for key, count, all_names in (("changed_steps", counts["changed"], changed), ("failed_steps", counts["failed"], failed)):
        uniq = list(dict.fromkeys(plain_name(t) for t in all_names))
        out[key] = uniq[:MAX_STEPS] if count else []

    def text():
        return (json.dumps(out, ensure_ascii=False) + "\n").encode()
    while len(text()) > MAX_SUMMARY:
        longest = max(("changed_steps", "failed_steps"), key=lambda k: len(out[k]))
        out[longest].pop()
    # Only into the regular file that pullgate made: never through a link,
    # and never a wait for the reader of a pipe.
    fd = os.open(dest, os.O_WRONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with open(fd, "wb") as f:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            return 1
        f.truncate(0)
        f.write(text())
    return 0


def main(argv):
    ap = argparse.ArgumentParser()
    ap.add_argument("cmd")
    ap.add_argument("--tree")
    ap.add_argument("--old", default="")
    ap.add_argument("--playbook", action="append", default=[])
    ap.add_argument("--inventory", default="localhost,")
    ap.add_argument("--limit", default="")
    ap.add_argument("--changed")
    ap.add_argument("--log")
    ap.add_argument("--names")
    ap.add_argument("--out")
    ap.add_argument("--rc", type=int, default=0)
    ap.add_argument("--show-values", action="store_true")
    ap.add_argument("--use-tree-config", action="store_true")
    ap.add_argument("--dry-run-first", action="store_true")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--no-time-limit", action="store_true")
    a = ap.parse_args(argv)
    try:
        if a.cmd == "rules":
            rules(a.tree, a.playbook, a.inventory)
        elif a.cmd == "relevant":
            _, related = reasons(a.tree, a.playbook, a.inventory, a.limit, changed_list(a.changed))
            return 0 if related else 3
        elif a.cmd == "summary":
            summary(a.old, a.tree, a.playbook, a.inventory, a.limit, a.show_values, a.use_tree_config, a.dry_run_first, a.changed)
        elif a.cmd == "recap":
            recap(a.log, a.dry_run)
        elif a.cmd in ("names", "steps"):
            # Never hold the apply: SIGALRM ends this process. The drift
            # run has its own time limit, and needs the names.
            if not a.no_time_limit:
                signal.alarm(SUMMARY_SECONDS)
            if a.cmd == "names":
                print(json.dumps(task_names(a.tree)))
                return 0
            return steps(a.names, a.log, a.rc, a.dry_run, a.out)
        elif a.cmd == "changed":
            return changed_tasks(a.names, a.log)
        else:
            print("ansible.py: unknown command %s" % a.cmd, file=sys.stderr)
            return 2
    except Refuse as e:
        print("refused: %s" % e, file=sys.stderr)
        return 1
    except (TypeError, AttributeError, KeyError) as e:
        print("refused: a value in the YAML files has the wrong type for this recipe (%s)" % e.__class__.__name__, file=sys.stderr)
        return 1
    except (OSError, ValueError) as e:
        print("ansible.py %s failed: %s" % (a.cmd, e.__class__.__name__), file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
