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
	"github.com/code6x/pullgate/internal/sink"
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
		return nil, ofCommit(errs...)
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
	d.autoPlugins()
	if err := checkLevels(cur, v.Instance, v.Options.SameUserOK); err != nil {
		d.errs = append(d.errs, ofCommit(err)...)
	}
	d.hostCheck()
	d.sinks()
	d.secretUsers()
	p := &Plan{Write: map[string][]byte{}, Old: old, New: cur}
	var err error
	if p.Changes, err = d.changes(); err != nil {
		return nil, append(d.errs, err)
	}
	d.keys(p.Changes)
	for _, n := range d.auto {
		if slices.ContainsFunc(p.Changes, func(c hostfolder.Change) bool {
			return c.Gate && (c.File == n+".toml" || c.File == n+hostfolder.KnownHostsSuffix)
		}) {
			d.refuse("%s.toml: a key of the gate changes for an instance in mode = \"auto\": from then on commits would run as root here with no tap under other rules. "+byHand+".\nOr set mode = \"ask\" too, or let root add %q to allow_auto of [config] in %s.toml on the host", n, n, d.v.Instance)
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

// use is a place of the config that names a plugin.
type use struct{ plugin, file, key string }

// uses are all places of a folder that name a plugin of the catalog
// (TestUses looks that no key is missing). [promotion] names a sink of its own
// instance, and [github] is a sink. The verifiers have no place: a command
// names one (pullgate recipe fetch --verifier), as it can name a source.
func uses(f *hostfolder.Folder) []use {
	var out []use
	for _, c := range f.Listener.Channels {
		out = append(out, use{c.Plugin, hostfolder.ListenerFile, "channel.plugin"})
	}
	for i := range f.Instances {
		in := &f.Instances[i]
		file := in.Name + ".toml"
		for _, s := range in.Config.Sinks {
			out = append(out, use{s.Plugin, file, "sink.plugin"})
		}
		if m := in.Config.Instances; m != nil {
			for _, a := range m.Allow {
				out = append(out, use{a.SourceID(), file, "instances.allow.source"})
			}
		}
		if in.Recipe != nil {
			out = append(out, use{in.Recipe.Src.SourceID(), in.Name + hostfolder.RecipeSuffix, "source"})
		}
	}
	return out
}

// autoPlugins: what a plugin does or says may decide what an instance in auto
// mode applies, with no later tap. So a plugin that such an instance names
// stays as it is, and so does each one that root runs for a command: a release
// source and a verifier.
func (d *decider) autoPlugins() {
	for _, n := range d.auto {
		names := map[string]string{}
		for _, u := range uses(d.old) {
			if u.file == n+".toml" || u.file == n+hostfolder.RecipeSuffix {
				names[u.plugin] = u.file + " names it"
			}
		}
		for i := range d.old.Catalog.Plugins {
			e := &d.old.Catalog.Plugins[i]
			why := names[e.ID]
			if why == "" && e.Type != sink.Type && e.Type != plugin.ChannelType {
				why = "root runs it, and any command can use it"
			}
			if why != "" && !reflect.DeepEqual(e, d.cur.Catalog.Find(e.ID)) {
				d.refuse("%s changes or removes %s (%s), and the instance %s is in mode = \"auto\": the plugin may decide what is applied there with no tap. "+byHand+".\nOr set mode = \"ask\" in %s.toml first, or let root add %q to allow_auto of [config] in %s.toml on the host", plugin.File, e.ID, why, n, n, n, d.v.Instance)
			}
		}
	}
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
	d.errs = append(d.errs, errf(format, a...))
}

// byHand is the end of an error about a change that no tap makes.
const byHand = "Fix: change it on the host as root, or, when root did that already, copy the file of the host into the folder; then the commit has nothing to change there"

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

// people: the name of an approver is what the instances, the passkeys and
// the config instance itself know, and the account is what taps. So a new
// pair of name and account needs a pairing for this commit, and so does a
// new right to reboot.
func (d *decider) people() {
	for _, a := range d.cur.Listener.Approvers {
		var was *config.Approver // the same name on the same channel
		for i, o := range d.old.Listener.Approvers {
			if o.Name == a.Name && o.Channel == a.Channel {
				was = &d.old.Listener.Approvers[i]
			}
		}
		same := was != nil && was.ID == a.ID
		if was != nil && !same && slices.ContainsFunc(d.old.Listener.Passkeys, func(k config.Passkey) bool { return k.Approver == a.Name && k.Channel == a.Channel }) {
			d.refuse("[[approver]] %q on the channel %s has a [[passkey]], and the commit gives this name another account. The passkey is of the person before. Fix: on the host use pullgate approver remove and pullgate approver add, then copy its %s", a.Name, a.Channel, hostfolder.ListenerFile)
			continue
		}
		const pair = " Fix: as root on the host run pullgate host-config pair --commit %s --channel %s with this person, then pullgate status %s --ask-again"
		switch {
		case d.paired(a.Channel, a.ID):
		case !same:
			d.refuse("[[approver]] %q on the channel %s is not on the host with this name, channel and ID. One tap must not let a new account in, or give an account the rights of another name."+pair, a.Name, a.Channel, d.sha, a.Channel, d.v.Instance)
		case a.Reboot && !was.Reboot:
			d.refuse("[[approver]] %q on the channel %s gets reboot = true. One tap must not give an account the right to reboot the host."+pair, a.Name, a.Channel, d.sha, a.Channel, d.v.Instance)
		}
	}
}

func (d *decider) paired(channel, id string) bool {
	return slices.ContainsFunc(d.v.Pairings, func(p Pairing) bool { return p.Commit == d.sha && p.Channel == channel && p.ID == id })
}

// channels: the chat of a channel may change to the private chat of a paired
// approver. Nothing else of a channel changes (keys), and not its plugin.
func (d *decider) channels() {
	fixed := []string{}
	for _, e := range plugin.Builtins {
		fixed = append(fixed, e.ID)
	}
	for _, u := range uses(d.old) {
		if u.file == hostfolder.ListenerFile && !slices.Contains(fixed, u.plugin) {
			fixed = append(fixed, u.plugin)
		}
	}
	b := d.cur.Listener
	for _, x := range d.old.Listener.Channels {
		i := slices.IndexFunc(b.Channels, func(y config.Channel) bool { return y.Name == x.Name })
		if i < 0 || reflect.DeepEqual(x.Settings["chat_id"], b.Channels[i].Settings["chat_id"]) {
			continue
		}
		id, _ := b.Channels[i].Settings["chat_id"].(int64)
		chat := strconv.FormatInt(id, 10)
		if _, ok := b.UpdateApprover(x.Name, chat); id <= 0 || !ok || !d.paired(x.Name, chat) {
			d.refuse("the channel %s has another chat_id. One tap must not send the questions to a chat that is not paired. Fix: use the private chat of an [[approver]] with update = true, and as root on the host run pullgate host-config pair --commit %s --channel %s from that account, then pullgate status %s --ask-again.\nFor a group: "+strings.TrimPrefix(byHand, "Fix: "), x.Name, d.sha, x.Name, d.v.Instance)
		}
	}
	for _, id := range fixed {
		if !reflect.DeepEqual(d.old.Catalog.Find(id), d.cur.Catalog.Find(id)) {
			d.refuse("%s changes %s, a plugin that pullgate ships or that a channel uses. "+byHand, plugin.File, id)
		}
	}
}

// levels: nothing gets a lower approval level.
func (d *decider) levels() {
	signed := func(f *hostfolder.Folder, own string) bool {
		return f.Listener.ApprovalLevel == config.LevelSigned || own == config.LevelSigned
	}
	if signed(d.old, "") && !signed(d.cur, "") {
		d.refuse("approval_level of %s is lower than on the host. "+byHand, hostfolder.ListenerFile)
	}
	for i := range d.cur.Instances {
		in := &d.cur.Instances[i]
		if signed(d.old, find(d.old, in.Name).Config.ApprovalLevel) && !signed(d.cur, in.Config.ApprovalLevel) {
			d.refuse("%s.toml: approval_level is lower than on the host. "+byHand, in.Name)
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
			// The rest is a plain name: the next error puts it in a command.
			if rest, ok := strings.CutPrefix(u, "pullgate-check-"); !ok || !config.ValidName(rest) || d.otherHas(in.Name, u) {
				d.refuse("%s.toml: check_user %q is not a user of its own. The check runs before a tap, and could change what the question of another instance shows. Fix: use pullgate-check-%s", in.Name, u, in.Name)
			} else if _, err := user.Lookup(u); err != nil && !d.v.Options.SameUserOK {
				d.refuse("%s.toml: there is no user %s on this host. Fix: as root run useradd --system --no-create-home --shell /usr/sbin/nologin %s", in.Name, u, u)
			}
		}
		for k, c := range map[string][2][]string{"drift": {a.Commands.Drift, b.Commands.Drift}, "reboot": {a.Commands.Reboot, b.Commands.Reboot}} {
			if (len(c[0]) == 0) != (len(c[1]) == 0) {
				d.refuse("%s.toml: [commands] %s is new or removed, and it needs a unit that is enabled or disabled. "+byHand, in.Name, k)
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

// secretOf is what a sink of the folder f can read, "" for nothing. A plugin
// that pullgate ships gets no other secret than its secret_file, and refuses
// settings that it does not know. Of any other plugin nobody can tell: a file
// may be in its settings, its args, its env or its program.
func secretOf(f *hostfolder.Folder, s config.Sink) string {
	e := f.Catalog.Find(s.Plugin)
	switch {
	case s.SecretFile != "":
		return fmt.Sprintf("the secret of %q", s.SecretFile)
	case e == nil || !e.Builtin:
		return "a secret that only the plugin " + s.Plugin + " knows"
	}
	return ""
}

// secrets are the plugins of the sinks of the host that can read a secret, and
// the users of these plugins, each with what it can read.
func (d *decider) secrets() (plugins, users map[string]string) {
	plugins, users = map[string]string{}, map[string]string{}
	for i := range d.old.Instances {
		for _, s := range d.old.Instances[i].Config.Sinks {
			what := secretOf(d.old, s)
			if what == "" {
				continue
			}
			plugins[s.Plugin] = what
			for _, u := range usersOf(d.old.Catalog.Find(s.Plugin)) {
				users[u] = what
			}
		}
	}
	// root reads every file; a new program of root is what the tap decides about.
	delete(users, "root")
	return plugins, users
}

// sinks: a secret of the host goes only where it went before. The settings
// of the sink are in the commit, the secret is on the host, and only the
// plugin knows which setting is an address. So a sink that can read a secret,
// or whose plugin gets one in another sink, needs the same one on the host:
// the file, the plugin and the settings (and secretUsers keeps the plugin as
// it is). A file that no sink has is not free: it may be the secret of a
// channel, or a key.
func (d *decider) sinks() {
	gets, _ := d.secrets()
	for i := range d.cur.Instances {
		in := &d.cur.Instances[i]
		for _, s := range in.Config.Sinks {
			what := cmp.Or(secretOf(d.cur, s), gets[s.Plugin])
			if what == "" || d.bound(s) {
				continue
			}
			d.refuse("%s.toml: the plugin of the sink %s can read %s, and no sink of this host has the same plugin, secret_file and settings. So the secret could go to another address. It is not a [[sink]] of this host yet. Fix: when root changed the sink on the host, copy the file of the host into the folder; for a new or changed sink, as root make the same [[sink]] on the host first (and its plugin in %s). Then the commit has nothing to change there", in.Name, s.Name, what, plugin.File)
		}
	}
}

// bound: a sink of the host has the same secret file, plugin and settings.
func (d *decider) bound(s config.Sink) bool {
	for i := range d.old.Instances {
		for _, o := range d.old.Instances[i].Config.Sinks {
			if o.SecretFile == s.SecretFile && o.Plugin == s.Plugin && reflect.DeepEqual(o.Settings, s.Settings) {
				return true
			}
		}
	}
	return false
}

// secretUsers: the user of a sink owns its secret file, so each program that
// runs as this user can read it. A commit neither changes a plugin that can
// read a secret, nor adds or changes another plugin with its user.
func (d *decider) secretUsers() {
	gets, reads := d.secrets()
	for i := range d.cur.Catalog.Plugins {
		e := &d.cur.Catalog.Plugins[i]
		if reflect.DeepEqual(d.old.Catalog.Find(e.ID), e) {
			continue
		}
		if what := gets[e.ID]; what != "" {
			d.refuse("%s changes %s, a plugin that can read %s, so it could go to another address. "+byHand, plugin.File, e.ID, what)
			continue
		}
		for _, u := range usersOf(e) {
			if what := reads[u]; what != "" {
				d.refuse("%s: the plugin %s is new or changes, and it runs as %s, a user that can read %s. Fix: give the plugin a user of its own, or change it on the host as root", plugin.File, e.ID, u, what)
			}
		}
	}
}

// usersOf are the users of the operations of a plugin.
func usersOf(e *plugin.Entry) []string {
	if e == nil {
		return nil
	}
	users := slices.Collect(maps.Values(e.Users))
	if e.User != "" { // else each operation has its own
		users = append(users, e.User)
	}
	slices.Sort(users)
	return slices.Compact(users)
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
