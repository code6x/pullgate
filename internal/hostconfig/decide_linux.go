package hostconfig

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os/user"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/hostfolder"
	"github.com/code6x/pullgate/internal/message"
	"github.com/code6x/pullgate/internal/plugin"
)

// Plan is what a commit changes on this host.
type Plan struct {
	Changes []hostfolder.Change
	// Lines are the changes as warnings of the summary, the ones that
	// guard the gate first. Each is shown whole.
	Lines []string
	// Write are the new files by name; nil removes the file.
	Write map[string][]byte
	// Old and New are the config before and after.
	Old, New *hostfolder.Folder
}

// Empty: the host is as the commit says.
func (p *Plan) Empty() bool { return len(p.Changes) == 0 }

// Decide compares the folder of the commit sha with the host. It returns
// every reason why the commit may not be asked or applied.
func Decide(v *View, files map[string][]byte, sha string) (*Plan, []error) {
	old, errs := hostfolder.Parse(v.Files, v.Options)
	if len(errs) > 0 {
		return nil, append([]error{errors.New("the config of the host itself has a problem")}, errs...)
	}
	cur, errs := hostfolder.Parse(files, v.Options)
	if len(errs) > 0 {
		return nil, errs
	}
	d := &decider{v: v, sha: sha, old: old, cur: cur}
	if !d.instances() {
		return nil, d.errs // the rules below need the same instances
	}
	d.own()
	d.people()
	d.channels()
	d.levels()
	d.eachInstance()
	if err := checkLevels(cur, v.Instance, v.Options.SameUserOK); err != nil {
		d.errs = append(d.errs, err)
	}
	d.hostCheck()
	d.sinks()
	p := &Plan{Write: map[string][]byte{}, Old: old, New: cur}
	var err error
	if p.Changes, err = d.changes(); err != nil {
		return nil, append(d.errs, err)
	}
	for _, n := range d.auto {
		if slices.ContainsFunc(p.Changes, func(c hostfolder.Change) bool {
			return c.Gate && (c.File == n+".toml" || c.File == n+hostfolder.KnownHostsSuffix)
		}) {
			d.refuse("%s.toml: a key of the gate changes for an instance in mode = \"auto\": from then on commits would run as root here with no tap under other rules. Fix: set mode = \"ask\" too, or let root add %q to allow_auto of [config] in %s.toml on the host", n, n, d.v.Instance)
		}
	}
	for _, c := range p.Changes {
		if b, ok := d.newFiles[c.File]; ok {
			p.Write[c.File] = b
		} else {
			p.Write[c.File] = nil
		}
	}
	if len(d.errs) == 0 {
		p.Lines = lines(p.Changes)
		if p.Lines == nil && !p.Empty() {
			d.refuse("its %d changes do not fit in one question, and pullgate never cuts one. Fix: make smaller commits, and apply them one after the other", len(p.Changes))
		}
	}
	if len(d.errs) > 0 {
		return nil, d.errs
	}
	return p, nil
}

type decider struct {
	v        *View
	sha      string
	old, cur *hostfolder.Folder
	newFiles map[string][]byte // what /etc/pullgate has after the commit
	auto     []string          // in auto mode before and after, and not in allow_auto
	errs     []error
}

func (d *decider) refuse(format string, a ...any) {
	d.errs = append(d.errs, fmt.Errorf(format, a...))
}

// byHand is the end of an error about a change that no tap makes.
const byHand = "Fix: change it on the host as root; then the commit has nothing to change there"

// instances: the same instances, from the same recipes.
func (d *decider) instances() bool {
	a, b := slices.Sorted(slices.Values(d.old.Listener.Instances)), slices.Sorted(slices.Values(d.cur.Listener.Instances))
	for _, n := range b {
		if !slices.Contains(a, n) {
			d.refuse("%s is a new instance; the config instance does not add one yet. Fix: add it on the host (pullgate add, bootstrap --add or a manager), then commit its files", n)
		}
	}
	for _, n := range a {
		if !slices.Contains(b, n) {
			d.refuse("%s is an instance of the host and not in the commit; the config instance does not remove one yet. Fix: add its files to the folder, or remove the instance on the host by hand", n)
		}
	}
	if len(d.errs) > 0 {
		return false
	}
	for i := range d.cur.Instances {
		in := &d.cur.Instances[i]
		o := find(d.old, in.Name)
		if !sameRecipe(o.Recipe, in.Recipe) {
			d.refuse("%s%s names another recipe than the host has; the config instance does not change a recipe yet. Fix: run pullgate recipe update on the host (or let the apply of the instance do it), then write what the host has here", in.Name, hostfolder.RecipeSuffix)
		}
	}
	return true
}

func find(f *hostfolder.Folder, name string) *hostfolder.Instance {
	for i := range f.Instances {
		if f.Instances[i].Name == name {
			return &f.Instances[i]
		}
	}
	return nil
}

// sameRecipe: a is of the host, b of the commit. b may leave out the
// instance of the recipe.
func sameRecipe(a, b *hostfolder.Recipe) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Src == b.Src && a.SHA256 == b.SHA256 &&
		(b.RecipeInstance == "" || a.RecipeInstance == b.RecipeInstance) &&
		cmp.Or(a.SignerWorkflow, config.DefaultSignerWorkflow) == cmp.Or(b.SignerWorkflow, config.DefaultSignerWorkflow)
}

// own: the config instance is not changed by its own commits.
func (d *decider) own() {
	n := d.v.Instance
	if !bytes.Equal(d.old.Files[n+".toml"], d.cur.Files[n+".toml"]) || !bytes.Equal(hosts(find(d.old, n)), hosts(find(d.cur, n))) {
		d.refuse("%s.toml or its host keys differ from the host. This is the config instance itself, with the rules of root, so no commit changes it. Fix: copy the files of the host into the folder, or change them on the host as root", n)
	}
	for i := range d.cur.Instances {
		if in := &d.cur.Instances[i]; in.Name != n && in.Config.Config != nil {
			d.refuse("%s.toml has a [config] block; a host has one config instance, made by root. Fix: remove the block", in.Name)
		}
	}
}

// hosts are the known hosts that the host has for an instance: those of the
// folder, else the key of GitHub. nil: a local repo.
func hosts(in *hostfolder.Instance) []byte {
	if local, _ := gitx.LocalPath(in.Config.Repo.URL); local != "" {
		return nil
	}
	if in.KnownHosts != nil {
		return in.KnownHosts
	}
	return []byte(gitx.GitHubKnownHosts)
}

// people: a new account or chat needs a pairing for this commit.
func (d *decider) people() {
	for _, a := range d.cur.Listener.Approvers {
		if !slices.ContainsFunc(d.old.Listener.Approvers, func(o config.Approver) bool { return o.Channel == a.Channel && o.ID == a.ID }) && !d.paired(a.Channel, a.ID) {
			d.refuse("[[approver]] %q has an ID on the channel %s that is not an approver of this host. One tap must not let a new account in. Fix: as root on the host run pullgate host-config pair --commit %s --channel %s with this person, then pullgate status %s --ask-again", a.Name, a.Channel, d.sha, a.Channel, d.v.Instance)
		}
	}
}

func (d *decider) paired(channel, id string) bool {
	return slices.ContainsFunc(d.v.Pairings, func(p Pairing) bool { return p.Commit == d.sha && p.Channel == channel && p.ID == id })
}

// channels: what speaks for an approver does not change with a tap. The
// chat may change to the private chat of a paired approver.
func (d *decider) channels() {
	a, b := d.old.Listener, d.cur.Listener
	same := len(a.Channels) == len(b.Channels)
	for i := 0; same && i < len(a.Channels); i++ {
		x, y := a.Channels[i], b.Channels[i]
		same = x.Name == y.Name && x.Plugin == y.Plugin && x.SecretFile == y.SecretFile &&
			reflect.DeepEqual(noChat(x.Settings), noChat(y.Settings)) &&
			reflect.DeepEqual(d.old.Catalog.Find(x.Plugin), d.cur.Catalog.Find(y.Plugin))
		if !same || reflect.DeepEqual(x.Settings["chat_id"], y.Settings["chat_id"]) {
			continue
		}
		id, _ := y.Settings["chat_id"].(int64)
		chat := strconv.FormatInt(id, 10)
		if _, ok := b.UpdateApprover(y.Name, chat); id <= 0 || !ok || !d.paired(y.Name, chat) {
			d.refuse("the channel %s has another chat_id. One tap must not send the questions to a chat that is not paired. Fix: use the private chat of an [[approver]] with update = true, and as root on the host run pullgate host-config pair --commit %s --channel %s from that account, then pullgate status %s --ask-again. For a group: %s", y.Name, d.sha, y.Name, d.v.Instance, byHand)
		}
	}
	if !same {
		d.refuse("the [[channel]] tables of %s, or a plugin of a channel in %s, differ from the host. They carry the answers of the approvers, so no commit changes more than chat_id. %s", hostfolder.ListenerFile, plugin.File, byHand)
	}
	if !reflect.DeepEqual(a.Passkeys, b.Passkeys) || !reflect.DeepEqual(a.Signing, b.Signing) {
		d.refuse("[[passkey]] or [signing] of %s differ from the host. Fix: use pullgate approver add or remove on the host, then copy its %s", hostfolder.ListenerFile, hostfolder.ListenerFile)
	}
	if !reflect.DeepEqual(a.Updates, b.Updates) {
		d.refuse("[updates] of %s differs from the host. It says how pullgate itself is updated and checked. %s", hostfolder.ListenerFile, byHand)
	}
	for _, e := range plugin.Builtins {
		if !reflect.DeepEqual(d.old.Catalog.Find(e.ID), d.cur.Catalog.Find(e.ID)) {
			d.refuse("%s changes %s, a plugin that pullgate ships. %s", plugin.File, e.ID, byHand)
		}
	}
}

func noChat(s map[string]any) map[string]any {
	c := maps.Clone(s)
	delete(c, "chat_id")
	if len(c) == 0 {
		return nil
	}
	return c
}

// levels: nothing gets a lower approval level.
func (d *decider) levels() {
	signed := func(f *hostfolder.Folder, own string) bool {
		return f.Listener.ApprovalLevel == config.LevelSigned || own == config.LevelSigned
	}
	if signed(d.old, "") && !signed(d.cur, "") {
		d.refuse("approval_level of %s is lower than on the host. %s", hostfolder.ListenerFile, byHand)
	}
	for i := range d.cur.Instances {
		in := &d.cur.Instances[i]
		if signed(d.old, find(d.old, in.Name).Config.ApprovalLevel) && !signed(d.cur, in.Config.ApprovalLevel) {
			d.refuse("%s.toml: approval_level is lower than on the host. %s", in.Name, byHand)
		}
	}
}

func (d *decider) eachInstance() {
	r := d.v.Rules
	for i := range d.cur.Instances {
		in := &d.cur.Instances[i]
		o := find(d.old, in.Name)
		a, b := o.Config, in.Config
		if b.Mode == config.ModeAuto && !slices.Contains(r.AllowAuto, in.Name) {
			if a.Mode != config.ModeAuto {
				d.refuse("%s.toml: mode = \"auto\" applies every commit with no tap. Fix: keep mode = \"ask\", or let root add %q to allow_auto of [config] in %s.toml on the host", in.Name, in.Name, d.v.Instance)
			} else {
				d.auto = append(d.auto, in.Name)
			}
		}
		kept := func(p string) bool { return slices.Contains(b.Watch.Paths, p) }
		if len(a.Watch.Paths) > 0 && !slices.ContainsFunc(a.Watch.Paths, kept) && !slices.Contains(r.AllowEmptyWatch, in.Name) {
			d.refuse("%s.toml: [watch] paths keeps no pattern that the host has, so what was watched gets no warning. Fix: keep one of them, or let root add %q to allow_empty_watch of [config] in %s.toml on the host", in.Name, in.Name, d.v.Instance)
		}
		if u := b.Commands.CheckUser; u != a.Commands.CheckUser {
			// Its commands run before a tap.
			if !strings.HasPrefix(u, "pullgate-check-") || d.otherHas(in.Name, u) {
				d.refuse("%s.toml: check_user %s is not a user of its own. The check runs before a tap, and could change what the question of another instance shows. Fix: use pullgate-check-%s", in.Name, u, in.Name)
			} else if _, err := user.Lookup(u); err != nil && !d.v.Options.SameUserOK {
				d.refuse("%s.toml: there is no user %s on this host. Fix: as root run useradd --system --no-create-home --shell /usr/sbin/nologin %s", in.Name, u, u)
			}
		}
		for k, c := range map[string][2][]string{"drift": {a.Commands.Drift, b.Commands.Drift}, "reboot": {a.Commands.Reboot, b.Commands.Reboot}} {
			if (len(c[0]) == 0) != (len(c[1]) == 0) {
				d.refuse("%s.toml: [commands] %s is new or removed, and it needs a unit that is enabled or disabled. %s", in.Name, k, byHand)
			}
		}
	}
}

// otherHas: an instance other than name has this check user, on the host or
// in the commit.
func (d *decider) otherHas(name, checkUser string) bool {
	for _, f := range []*hostfolder.Folder{d.old, d.cur} {
		for i := range f.Instances {
			if in := &f.Instances[i]; in.Name != name && in.Config.Commands.CheckUser == checkUser {
				return true
			}
		}
	}
	return false
}

func (d *decider) hostCheck() {
	a, b := d.old.Listener.HostCheck, d.cur.Listener.HostCheck
	if a == nil || d.v.Rules.AllowHostCheckOff {
		return
	}
	if b == nil || !slices.Equal(a.Command, b.Command) || (a.Every != 0 && (b.Every == 0 || b.Every > a.Every)) ||
		b.NoticesPerDay < a.NoticesPerDay ||
		// Also a new file for failures: with the URL of the good runs in it,
		// a sick host would look healthy.
		((a.HeartbeatURLFile != "" || a.HeartbeatFailURLFile != "") && (a.HeartbeatURLFile != b.HeartbeatURLFile || a.HeartbeatFailURLFile != b.HeartbeatFailURLFile)) {
		d.refuse("[host_check] of %s is removed, has another command or heartbeat file, fewer notices, or a longer interval (or \"off\"). Then a sick host could look healthy. Fix: keep them, or let root set allow_host_check_off = true in [config] of %s.toml on the host", hostfolder.ListenerFile, d.v.Instance)
	}
}

// sinks: a secret of the host goes only where it went before. The settings
// of the sink are in the commit, the secret is on the host, and only the
// plugin knows which setting is an address.
func (d *decider) sinks() {
	for i := range d.cur.Instances {
		in := &d.cur.Instances[i]
		for _, s := range in.Config.Sinks {
			known, same := false, false
			for j := range d.old.Instances {
				for _, o := range d.old.Instances[j].Config.Sinks {
					if s.SecretFile == "" || o.SecretFile != s.SecretFile {
						continue
					}
					known = true
					same = same || (o.Plugin == s.Plugin && reflect.DeepEqual(o.Settings, s.Settings) &&
						reflect.DeepEqual(d.old.Catalog.Find(o.Plugin), d.cur.Catalog.Find(s.Plugin)))
				}
			}
			if known && !same {
				d.refuse("%s.toml: the sink %s gives the secret of %s to another plugin or with other settings, so it could go to another address. Fix: name a new secret_file for the new settings, or: %s", in.Name, s.Name, s.SecretFile, byHand)
			}
		}
	}
}

// changes is the difference between the host and what it has after the
// commit.
func (d *decider) changes() ([]hostfolder.Change, error) {
	before, after := *d.old, *d.cur
	before.Files, after.Files = maps.Clone(d.old.Files), maps.Clone(d.cur.Files)
	delete(before.Files, hostfolder.ReadmeFile)
	delete(after.Files, hostfolder.ReadmeFile)
	for i := range d.cur.Instances {
		in := &d.cur.Instances[i]
		n := in.Name
		if h := hosts(in); h != nil {
			after.Files[n+hostfolder.KnownHostsSuffix] = h
		}
		// instances refused another recipe: the text may differ.
		delete(before.Files, n+hostfolder.RecipeSuffix)
		delete(after.Files, n+hostfolder.RecipeSuffix)
	}
	d.newFiles = after.Files
	return hostfolder.Diff(&before, &after, d.v.Options)
}

// lines are the changes as warnings, or nil when they do not all fit.
func lines(changes []hostfolder.Change) []string {
	var out []string
	for _, gate := range []bool{true, false} {
		for _, c := range changes {
			if c.Gate != gate {
				continue
			}
			label := "change"
			if gate {
				label = strings.TrimPrefix(hostfolder.GateMark, "⚠ ")
			}
			at := c.File
			if c.Key != "" {
				at += ": " + c.Key
			}
			parts := message.WarnParts(label, at+": "+c.Old+" → "+c.New)
			if parts == nil {
				return nil
			}
			out = append(out, parts...)
		}
	}
	if len(out) > message.MaxWarnings {
		return nil
	}
	return out
}
