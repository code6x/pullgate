package bootstrap

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/hostfolder"
	"github.com/code6x/pullgate/internal/owned"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/telegram"
)

// DefaultRepoDir is the folder of --from-repo when --repo-dir is not given.
const DefaultRepoDir = "pullgate"

// hostRepoName is the name of the key and the known hosts file that read the
// repo of --from-repo. "_" starts no instance name.
const hostRepoName = "_host-repo"

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// checkFromRepo checks the flags of --from-repo.
func (o *Options) checkFromRepo() error {
	if o.Setup == nil {
		return errors.New("--from-repo needs the setup of the host. This is a bug in pullgate")
	}
	if len(o.Instances) > 0 || o.Recipe != "" || o.Manager || o.Add || o.ReplaceConfig || len(o.Allow) > 0 || o.Fetcher.Bundle != "" || o.Fetcher.Workflow != "" {
		return errors.New("--from-repo takes everything from the folder of the repo. Fix: leave out --instance, --recipe, --manager, --add, --allow, --replace-config, --bundle and --signer-workflow")
	}
	if err := config.CheckAPIURL(o.APIURL, DefaultAPI); err != nil {
		return fmt.Errorf("--api-url: %w", err)
	}
	if o.APIURL != DefaultAPI && !strings.HasPrefix(o.APIURL, "http://127.0.0.1:") {
		return fmt.Errorf("--api-url: bootstrap talks only to %s, or to a test server on http://127.0.0.1:PORT", DefaultAPI)
	}
	in := o.hostRepo
	local, err := gitx.LocalPath(in.URL)
	if err != nil {
		return errors.New("--from-repo: it is not an ssh url or a local path; it is not shown, as it may hold a password. Fix: give git@HOST:OWNER/REPO.git, ssh://git@HOST/PATH or a local path")
	}
	if !gitx.ValidBranch(in.Branch) {
		return fmt.Errorf("--branch %q: not a plain branch name", in.Branch)
	}
	if err := gitx.ValidFolder(in.Dir); err != nil {
		return fmt.Errorf("--repo-dir: %w. Fix: give a folder of the repo, relative to its top, like %s", err, DefaultRepoDir)
	}
	if o.Commit != "" && !commitRE.MatchString(o.Commit) {
		return fmt.Errorf("--commit %q: not a full commit ID. Fix: give the 40 hex characters that git rev-parse shows", o.Commit)
	}
	if local != "" {
		if in.DeployKey != "" || in.KnownHosts != "" {
			return errors.New("--from-repo: a local repo needs no key. Fix: leave out --deploy-key and --known-hosts")
		}
		return nil
	}
	if in.DeployKey != "" {
		if err := checkSharedKey(in.DeployKey); err != nil {
			return fmt.Errorf("--deploy-key: %w", err)
		}
	}
	host, err := gitx.SSHHost(in.URL)
	if err != nil {
		return fmt.Errorf("--from-repo: %w", err)
	}
	if in.KnownHosts == "" && !strings.EqualFold(host, "github.com") && !knowsRepo(filepath.Join(o.EtcDir, hostRepoName+".known_hosts"), in.URL) {
		return fmt.Errorf("--from-repo: pullgate knows the host keys of github.com only. Fix: run ssh-keyscan for %s, compare the fingerprints with the ones your git host publishes, and give --known-hosts FILE", host)
	}
	return nil
}

// knowsRepo reports whether the known hosts file p has the git host of url:
// a run before this one may have had another host.
func knowsRepo(p, url string) bool {
	b, err := os.ReadFile(p) //nolint:gosec // a file in root's config folder; it is only searched here
	return err == nil && gitx.KnowsHost(string(b), url)
}

// fromRepo is "pullgate bootstrap --from-repo": it sets up every instance
// of the folder (DESIGN.md section 36). It never changes a config that is
// on the host already: a difference is an error, before anything of the
// folder is written.
func (o *Options) fromRepo(ctx context.Context) error {
	if err := o.checkFromRepo(); err != nil {
		return err
	}
	etc := o.EtcDir
	if _, err := os.Lstat(etc); errors.Is(err, fs.ErrNotExist) {
		etc = filepath.Dir(etc)
	}
	if err := safedir.CheckParents(etc, o.Setup.UID); err != nil {
		return fmt.Errorf("%s is not safe: %w", etc, err)
	}
	if err := o.checkHost(ctx); err != nil {
		return err
	}
	if err := o.Setup.checkBinary(o.Setup.unitsDiffer()); err != nil {
		return err
	}
	if err := o.dirs(); err != nil {
		return err
	}
	key, err := o.readFolder(ctx)
	if err != nil {
		return err
	}
	f := o.folder
	pending, err := o.compareHost(ctx)
	if err != nil {
		return err
	}
	paired := !pending[hostfolder.ListenerFile] && !pending[tokenFile]
	if len(pending) == 0 {
		o.say("Every file of the folder is on this host already. Checking the host with pullgate doctor:")
		if o.Setup.Doctor(ctx, false, nil) == 0 {
			o.say("Nothing to do: the host is as the folder says. Nothing was changed.")
			return nil
		}
		o.say("The files are the same, but doctor found a problem: the setup goes on.")
	}
	if err := o.checkFolderHere(); err != nil {
		return err
	}
	if err := o.canConfirm(paired); err != nil {
		return err
	}
	for i := range f.Instances {
		in := &f.Instances[i]
		o.Instances = append(o.Instances, o.folderInstance(in))
	}
	if err := o.checkOldUsers(); err != nil {
		return err
	}
	if err := o.withUpdateLock(ctx, func() error {
		if err := o.users(ctx); err != nil {
			return err
		}
		return o.units(ctx)
	}); err != nil {
		return err
	}
	// After the users: a secret file belongs to one of them.
	if err := o.missingFiles(); err != nil {
		return err
	}
	// Nothing that the folder names runs before the owner confirmed it: a
	// release source and the setup of a recipe run as root.
	if err := o.plan(); err != nil {
		return err
	}
	if paired {
		// The chat that hears about the deploy keys. With an error, sendKey
		// says that it sent nothing, and the terminal has the key.
		o.chat, _ = o.pairedChat()
		err = o.confirm(ctx)
	} else {
		err = o.pairFolder(ctx)
	}
	if err != nil {
		return err
	}
	runs := map[string]*recipeRun{}
	for i := range f.Instances {
		in := &f.Instances[i]
		if in.Recipe == nil || !pending[in.Name+recipeFile] {
			continue
		}
		if runs[in.Name], err = o.folderRecipe(ctx, in); err != nil {
			return fmt.Errorf("instance %s: %w", in.Name, err)
		}
	}
	if err := o.folderKeys(ctx, key); err != nil {
		return err
	}
	if b, ok := f.Files[plugin.File]; ok && pending[plugin.File] {
		if err := o.withUpdateLock(ctx, func() error {
			if err := o.stillFree(plugin.File); err != nil {
				return err
			}
			return state.WriteFileAtomic(filepath.Join(o.EtcDir, plugin.File), b, 0o644)
		}); err != nil {
			return err
		}
	}
	// One instance after the other, so one recipe lock at a time.
	one := func(in *hostfolder.Instance) error {
		if in.Recipe != nil && (runs[in.Name] != nil || pending[in.Name+".toml"]) {
			free, err := o.lockRecipes(ctx, o.lockWait(DefaultLockWait), in.Name)
			if err != nil {
				return err
			}
			defer free()
		}
		if rr := runs[in.Name]; rr != nil {
			// The setup of an old version must not run over a newer one.
			if err := o.withUpdateLock(ctx, func() error { return o.instanceSame(in.Name, pending) }); err != nil {
				return err
			}
			// With a record, the setup ran: only the recipe folder was gone.
			if o.folderRecords[in.Name] == nil {
				if err := o.runSetup(ctx, in.Name, rr); err != nil {
					return err
				}
			} else if len(rr.picks[in.Name].Setup) > 0 {
				o.say("%s: the setup of its recipe ran on this host before, so it does not run again. If its files are missing too, run it by hand.", in.Name)
			}
		}
		if err := o.instanceDirs(in.Name); err != nil {
			return err
		}
		return o.writeFolderInstance(ctx, in, runs[in.Name], pending)
	}
	for i := range f.Instances {
		if err := one(&f.Instances[i]); err != nil {
			return err
		}
	}
	if err := o.withUpdateLock(ctx, func() error { return o.enable(ctx) }); err != nil {
		return err
	}
	o.say("Done. The host is set up from %s of the repo, commit %s.", o.hostRepo.Dir, o.folderSHA)
	return nil
}

// Names in pending that are no file of the folder.
const (
	recipeFile = ".recipe" // NAME.recipe: the record, and the setup of the recipe
	tokenFile  = "bot-token"
)

// readFolder fetches the repo, reads the folder of its tip, and checks it.
// It returns the deploy key of the repo ("" for a local one).
func (o *Options) readFolder(ctx context.Context) (string, error) {
	in := o.hostRepo
	in.Name = hostRepoName
	key, kh := "", ""
	if local, _ := gitx.LocalPath(in.URL); local == "" {
		if key = in.DeployKey; key == "" {
			key = filepath.Join(o.EtcDir, hostRepoName+".key")
			if checkSharedKey(key) != nil { // not there, or not good: make it, or say what is wrong
				if err := o.deployKey(ctx, in, key); err != nil {
					return "", err
				}
			}
		}
		kh = filepath.Join(o.EtcDir, hostRepoName+".known_hosts")
		same := config.CheckConfigFile(kh, o.Setup.UID) == nil && knowsRepo(kh, in.URL)
		if same && in.KnownHosts != "" {
			given, err1 := os.ReadFile(in.KnownHosts)
			there, err2 := os.ReadFile(kh) //nolint:gosec // checked just above
			same = err1 == nil && err2 == nil && bytes.Equal(given, there)
		}
		if !same {
			if err := o.knownHosts(ctx, in, kh); err != nil {
				return "", err
			}
		}
	}
	if err := o.waitRemote(ctx, in, key, kh); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "pullgate-from-repo-")
	if err != nil {
		return "", err
	}
	dest := filepath.Join(tmp, "folder")
	defer func() {
		_ = gitx.RemoveTree(dest)
		_ = os.RemoveAll(tmp)
	}()
	g := &gitx.Git{Dir: filepath.Join(tmp, "repo.git"), Home: tmp, UID: o.Setup.UID, Key: key, KnownHosts: kh, Folder: in.Dir}
	if err := g.Init(ctx); err != nil {
		return "", err
	}
	if o.folderSHA, err = g.Fetch(ctx, in.URL, in.Branch); err != nil {
		return "", fmt.Errorf("--from-repo: %w", err)
	}
	if o.Commit != "" && o.Commit != o.folderSHA {
		return "", fmt.Errorf("the branch %s is at the commit %s, not at the --commit %s. Nothing of the folder was written. Fix: read what changed, then give the new commit", in.Branch, o.folderSHA, o.Commit)
	}
	if _, err := g.Export(ctx, o.folderSHA, dest, gitx.Limits{MaxFiles: hostfolder.MaxFiles, MaxBytes: hostfolder.MaxFiles * hostfolder.MaxFile}, -1); err != nil {
		return "", fmt.Errorf("the folder %s of commit %s: %w. Fix: give --repo-dir, the folder with listener.toml", in.Dir, o.folderSHA, err)
	}
	files, err := hostfolder.ReadDir(dest)
	if err != nil {
		return "", fmt.Errorf("the folder %s of commit %s: %w", in.Dir, o.folderSHA, err)
	}
	f, errs := hostfolder.Parse(files, hostfolder.Options{Test: o.AllowTestServer, SameUserOK: o.Setup.UID != 0, EtcDir: o.EtcDir, RecipeDir: o.Fetcher.Dir})
	if len(errs) > 0 {
		for _, e := range errs {
			o.say("PROBLEM  %s", visible(e.Error()))
		}
		return "", fmt.Errorf("the folder %s of commit %s has %d problem(s) (above). Nothing of it was written. Fix: correct them in the repo (pullgate config check finds the same), then run this again", in.Dir, o.folderSHA, len(errs))
	}
	o.folder = f
	o.say("The folder %s of commit %s: %d instance(s): %s.", in.Dir, o.folderSHA, len(f.Instances), strings.Join(f.Listener.Instances, ", "))
	for _, n := range f.Notes {
		o.say("note     %s", visible(n))
	}
	return key, nil
}

// folderHosts is the known hosts file of an instance: the one of the
// folder, else the GitHub key that pullgate carries. nil: a local repo.
func folderHosts(in *hostfolder.Instance) []byte {
	if local, _ := gitx.LocalPath(in.Config.Repo.URL); local != "" {
		return nil
	}
	if in.KnownHosts != nil {
		return in.KnownHosts
	}
	return []byte(GitHubKnownHosts)
}

// compareHost compares the config of the host with the folder. It returns
// what is missing on the host. Anything that is there and differs is an
// error: a change of a host that runs needs a tap, not a bootstrap.
func (o *Options) compareHost(ctx context.Context) (map[string]bool, error) {
	f := o.folder
	pending := map[string]bool{}
	o.folderRecords = map[string]*recipe.InstanceRecord{}
	var differ []string
	err := o.withUpdateLock(ctx, func() error {
		look := func(name string, want []byte) error {
			p := filepath.Join(o.EtcDir, name)
			if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
				pending[name] = true
				return nil
			}
			if err := config.CheckConfigFile(p, o.Setup.UID); err != nil {
				return err
			}
			b, err := os.ReadFile(p) //nolint:gosec // checked just above
			if err != nil {
				return err
			}
			if want == nil || !bytes.Equal(b, want) {
				differ = append(differ, name)
			}
			return nil
		}
		if err := look(hostfolder.ListenerFile, f.Files[hostfolder.ListenerFile]); err != nil {
			return err
		}
		if err := look(plugin.File, f.Files[plugin.File]); err != nil {
			return err
		}
		if _, ok := f.Files[plugin.File]; !ok {
			delete(pending, plugin.File) // not here, and not in the folder
		}
		if _, err := os.Lstat(filepath.Join(o.EtcDir, tokenFile)); errors.Is(err, fs.ErrNotExist) {
			pending[tokenFile] = true
		} else if err != nil {
			return err
		}
		for i := range f.Instances {
			in := &f.Instances[i]
			if err := look(in.Name+".toml", f.Files[in.Name+".toml"]); err != nil {
				return err
			}
			if kh := folderHosts(in); kh != nil {
				if err := look(in.Name+hostfolder.KnownHostsSuffix, kh); err != nil {
					return err
				}
				if _, err := os.Lstat(in.Config.Repo.DeployKey); err != nil {
					pending[in.Config.Repo.DeployKey] = true
				}
			}
			r, err := recipe.ReadInstanceRecord(recipe.RecordPath(o.EtcDir, in.Name))
			if err == nil {
				o.folderRecords[in.Name] = r
			}
			switch {
			case errors.Is(err, fs.ErrNotExist):
				if in.Recipe != nil {
					pending[in.Name+recipeFile] = true
				}
			case err != nil:
				return err
			case in.Recipe == nil, r.SHA256 != in.Recipe.SHA256, r.Repo != in.Recipe.Src.Slug(), r.Version != in.Recipe.Src.Version, !sameRecipeFile(r, in.Recipe.Src),
				in.Recipe.RecipeInstance != "" && r.Instance != in.Recipe.RecipeInstance,
				cmp.Or(r.SignerWorkflow, config.DefaultSignerWorkflow) != cmp.Or(in.Recipe.SignerWorkflow, config.DefaultSignerWorkflow):
				differ = append(differ, in.Name+recipeFile)
			default:
				if _, err := os.Lstat(in.Recipe.Dir(o.Fetcher.Dir)); err != nil {
					pending[in.Name+recipeFile] = true
				}
			}
		}
		names, err := config.InstanceNames(o.EtcDir)
		if err != nil {
			return err
		}
		for _, n := range names {
			if !slices.Contains(f.Listener.Instances, n) {
				differ = append(differ, n+".toml")
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(differ) > 0 {
		slices.Sort(differ)
		return nil, fmt.Errorf("this host has another config than the folder: %s in %s. bootstrap --from-repo sets up a new host, or goes on with one that it began; it never changes a config that is there. Nothing of the folder was written. Fix: make the folder the same as the host, or, to start new, move the files away", strings.Join(differ, ", "), o.EtcDir)
	}
	return pending, nil
}

// sameRecipeFile reports whether the record r names the release source, the
// base and the file of want. With the project and the version, that is also the
// URL. A manager records a GitHub release without a URL.
func sameRecipeFile(r *recipe.InstanceRecord, want recipe.Source) bool {
	id, base, file := r.Source, r.Base, r.File
	if r.URL != "" {
		s, err := recipe.ParseURL(r.URL)
		if err != nil {
			return false
		}
		id, base, file = s.SourceID(), s.Base, s.File
	}
	return id == want.SourceID() && base == want.Base && file == want.File
}

// checkFolderHere checks the folder against this host and this run, before
// anything of it is written.
func (o *Options) checkFolderHere() error {
	f := o.folder
	l := f.Listener
	if l.APIURL != o.APIURL {
		return fmt.Errorf("the api_url of the first channel in %s is not the --api-url of this run. Fix: remove api_url from the folder", hostfolder.ListenerFile)
	}
	ch := l.Channels[0]
	if ch.Plugin != config.ChannelTelegram || ch.SecretFile != "" {
		return fmt.Errorf("the first channel %s is not channel-telegram with the token in %s. bootstrap pairs you through that bot, so that the folder alone cannot say who may approve. Fix: make it the first [[channel]], without secret_file", ch.Name, filepath.Join(o.EtcDir, tokenFile))
	}
	if u := l.Updates.ListenerUser; u != o.Setup.ListenerUser {
		return fmt.Errorf("[updates] listener_user is %q, but bootstrap sets up the user %q. Fix: remove the key from the folder", u, o.Setup.ListenerUser)
	}
	for _, n := range o.AllowAuto {
		if !slices.Contains(l.Instances, n) {
			return fmt.Errorf("--allow-auto %s: the folder has no such instance", n)
		}
	}
	for i := range f.Instances {
		in := &f.Instances[i]
		if in.Config.Mode == config.ModeAuto && !slices.Contains(o.AllowAuto, in.Name) {
			return fmt.Errorf("instance %s has mode = \"auto\": every commit is applied as root with no tap. Nothing of the folder was written. Fix: set mode = \"ask\" in the folder, or, when you want this, run this again with --allow-auto %s", in.Name, in.Name)
		}
	}
	return nil
}

// canConfirm: somebody can answer in this run.
func (o *Options) canConfirm(paired bool) error {
	switch {
	case !paired && !o.TokenStdin && o.terminal() == nil:
		return fmt.Errorf("%w. Nothing of the folder was written. %s", errNoTerminal, fixNoTerminal)
	case paired && o.Commit == "" && o.terminal() == nil:
		return fmt.Errorf("somebody must confirm the folder, but stdin is not a terminal. Nothing of the folder was written. Fix: run this in a terminal, or read the folder of the commit %s and give --commit %s", o.folderSHA, o.folderSHA)
	}
	return nil
}

// missingFiles names every file that root must place, at once.
func (o *Options) missingFiles() error {
	f := o.folder
	l := f.Listener
	var missing []string
	need := func(what, p, user string) {
		if p == "" {
			return
		}
		if _, err := os.Lstat(p); err != nil {
			missing = append(missing, fmt.Sprintf("%q (%s; the owner is %s)", p, what, user))
		}
	}
	for i, ch := range l.Channels {
		if i > 0 {
			if ch.SecretFile != "" {
				need("the secret of the channel "+ch.Name+", mode 0600", ch.SecretFile, l.ChannelUser(i))
				if !o.noCredential(ch.Name) {
					missing = append(missing, fmt.Sprintf("%q (the channel %s has secret_file, so its unit must not wait for %s: make this file with the two lines [Service] and LoadCredential= ; the owner is root)",
						filepath.Join(o.Setup.UnitDir, "pullgate-channel@"+ch.Name+".service.d", "secret-file.conf"), ch.Name, filepath.Join(o.EtcDir, "channel-"+ch.Name+".secret")))
				}
			} else { // systemd reads it as root, as a credential of the unit
				need("the secret of the channel "+ch.Name+", mode 0600", filepath.Join(o.EtcDir, "channel-"+ch.Name+".secret"), "root")
			}
		}
	}
	if h := l.HostCheck; h != nil {
		need("the heartbeat URL, mode 0600", h.HeartbeatURLFile, "root")
		need("the heartbeat URL for a failure, mode 0600", h.HeartbeatFailURLFile, "root")
	}
	// A file of a recipe comes with the recipe.
	program := func(what string, argv []string) {
		if len(argv) > 0 && !strings.HasPrefix(argv[0], filepath.Clean(o.Fetcher.Dir)+"/") {
			need(what, argv[0], "root")
		}
	}
	if h := l.HostCheck; h != nil {
		program("the program of the host check", h.Command)
	}
	program("the program of the reboot", l.Reboot.Command)
	for i := range f.Catalog.Plugins {
		if p := &f.Catalog.Plugins[i]; !p.Builtin {
			program("the program of the plugin "+p.ID, []string{p.Path})
		}
	}
	for i := range f.Instances {
		in := &f.Instances[i]
		for _, s := range in.Config.Sinks {
			user := "the user of the sink"
			if e := f.Catalog.Find(s.Plugin); e != nil {
				user = e.UserOf(sink.OpPublish)
			}
			need("the secret of the sink "+s.Name+" of "+in.Name+", mode 0600", s.SecretFile, user)
		}
		if k := in.Config.Repo.DeployKey; k != "" && filepath.Dir(k) != filepath.Clean(o.EtcDir) {
			need("the deploy key of "+in.Name+", mode 0600", k, "root")
		}
		if in.Recipe != nil {
			continue // its setup may install programs: plan names the missing ones
		}
		for _, argv := range commandsOf(in) {
			program("a program of "+in.Name, argv)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		for _, m := range slices.Compact(missing) {
			o.say("MISSING  %s", m)
		}
		return fmt.Errorf("%d file(s) that the folder names are not on this host (above). Nothing of the folder was written. Fix: put them there as root (each with the owner that the list names), then run this again", len(slices.Compact(missing)))
	}
	return nil
}

func commandsOf(in *hostfolder.Instance) [][]string {
	c := in.Config.Commands
	return [][]string{c.Check, c.Summary, c.Apply, c.Health, c.Drift, c.Reboot}
}

// noCredential reports whether the drop-ins clear the LoadCredential= of
// the unit of a channel: without it, the unit does not start when the channel
// takes its secret from secret_file (contrib/systemd/pullgate-channel@.service).
// As in systemd, the drop-ins are read by their file name, the folder of the
// unit wins over the one of the template, and a later line counts.
func (o *Options) noCredential(ch string) bool {
	drops := map[string]string{} // file name: path
	for _, d := range []string{"pullgate-channel@.service.d", "pullgate-channel@" + ch + ".service.d"} {
		files, _ := filepath.Glob(filepath.Join(o.Setup.UnitDir, d, "*.conf"))
		for _, p := range files {
			drops[filepath.Base(p)] = p
		}
	}
	none := false
	for _, n := range slices.Sorted(maps.Keys(drops)) {
		b, _ := os.ReadFile(drops[n]) // a unit file of root; only this line is looked for
		section := ""
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "[") {
				section = l
			}
			if k, v, ok := strings.Cut(l, "="); ok && section == "[Service]" && strings.TrimSpace(k) == "LoadCredential" {
				none = strings.TrimSpace(v) == ""
			}
		}
	}
	return none
}

// recipeNotes are what the folder cannot say about an instance with a
// recipe: its own settings on the host, and programs that are not there.
func (o *Options) recipeNotes(in *hostfolder.Instance) {
	dir := filepath.Join(o.recipesEtc(), in.Name)
	if _, err := os.Lstat(dir); err != nil {
		o.say("    ⚠ %s is not on this host. If the recipe has its settings there, its setup writes the defaults, which may check less than the settings of the old host (for example no check of the signature of an image). To keep them, stop now, put the old folder there as root, then run this again", dir)
	}
	for _, argv := range commandsOf(in) {
		if len(argv) > 0 && !strings.HasPrefix(argv[0], filepath.Clean(o.Fetcher.Dir)+"/") {
			if _, err := os.Lstat(argv[0]); err != nil {
				o.say("    ⚠ the program %s is not on this host. If the setup of the recipe does not install it, stop now and put it there, or correct the path in the repo", visible(fmt.Sprintf("%q", argv[0])))
			}
		}
	}
}

// recipesEtc is where the recipes keep their settings: /etc/pullgate-recipes.
func (o *Options) recipesEtc() string { return filepath.Clean(o.EtcDir) + "-recipes" }

// plan prints every setting of the folder, and then what matters most of
// it, for the owner to read before the confirmation. Every setting, so
// that a key that weakens the gate is never left out of the list.
func (o *Options) plan() error {
	f := o.folder
	l := f.Listener
	o.say("\nThe folder %s of commit %s sets up this host. All its settings, without the comments:", visible(o.hostRepo.Dir), o.folderSHA)
	for _, n := range slices.Sorted(maps.Keys(f.Files)) {
		if !strings.HasSuffix(n, ".toml") {
			continue
		}
		var t map[string]any
		var b strings.Builder
		if _, err := toml.Decode(string(f.Files[n]), &t); err != nil {
			return fmt.Errorf("%s: not valid TOML", n)
		}
		if err := toml.NewEncoder(&b).Encode(t); err != nil {
			return fmt.Errorf("%s cannot be shown: %w. Nothing of the folder was written", n, err)
		}
		o.say("\n--- %s\n%s", n, strings.TrimRight(visible(b.String()), "\n"))
	}
	o.say("\nWhat to look at first:")
	argv := func(what string, a []string) {
		if len(a) > 0 {
			o.say("    %s: %s", what, visible(fmt.Sprintf("%q", a)))
		}
	}
	for i := range f.Instances {
		in := &f.Instances[i]
		c := in.Config
		o.say("  instance %s: mode %s, repo %s, branch %s", in.Name, c.Mode, visible(repoName(c.Repo.URL)), visible(c.Repo.Branch))
		if in.KnownHosts != nil {
			fps, err := gitx.Fingerprints(string(in.KnownHosts))
			if err != nil {
				return fmt.Errorf("%s%s: %w", in.Name, hostfolder.KnownHostsSuffix, err)
			}
			host, _ := gitx.SSHHost(c.Repo.URL)
			for _, fp := range fps {
				mark := ""
				if strings.EqualFold(host, "github.com") && fp != "ssh-ed25519 "+GitHubFingerprint {
					mark = "⚠ NOT the GitHub key that pullgate knows; compare it with the ones that GitHub publishes: "
				}
				o.say("    host key of the git host: %s%s", mark, visible(fp))
			}
		}
		if r := in.Recipe; r != nil {
			o.say("    recipe (root runs its setup): %s v%s, SHA-256 %s, release source %s", r.Src.Slug(), r.Src.Version, r.SHA256, r.Src.SourceID())
			if r.SignerWorkflow != "" && r.SignerWorkflow != config.DefaultSignerWorkflow {
				o.say("    ⚠ the recipe may be signed by another workflow: %s", visible(r.SignerWorkflow))
			}
			o.recipeNotes(in)
		}
		who := c.Commands.CheckUser
		if o.oldUsers[who] {
			who += " (⚠ this user was on the host before)"
		}
		argv("check, on each new commit BEFORE your tap, as "+who, c.Commands.Check)
		argv("summary, on each new commit BEFORE your tap, as "+who, c.Commands.Summary)
		argv("apply, as root", c.Commands.Apply)
		argv("health, as root", c.Commands.Health)
		argv("drift, as root on a timer", c.Commands.Drift)
		argv("reboot, as root", c.Commands.Reboot)
		if c.Limits.AllowOlder {
			o.say("    ⚠ allow_older: an older commit can be applied")
		}
		if len(c.Watch.Paths) == 0 {
			o.say("    ⚠ [watch] is empty: no path gets a warning")
		}
		if h := c.Config; h != nil {
			o.say("    ⚠ the config instance: a commit of %s changes the config of this host after a tap. With no more than that tap it may set mode = \"auto\" for %q, empty the watch list of %q, turn off the host check: %v", visible(c.Repo.Dir), h.AllowAuto, h.AllowEmptyWatch, h.AllowHostCheckOff)
		}
		if c.Instances != nil {
			o.say("    ⚠ a manager: it adds instances from its repo. On a new host every entry of its instances.toml is new to it: it refuses more than one new entry in one commit, and an instance that this folder sets up")
		}
	}
	if l.HostCheck != nil {
		argv("host check, as root on a timer with no tap", l.HostCheck.Command)
	}
	argv("reboot of the host, as root", l.Reboot.Command)
	for i := range f.Catalog.Plugins {
		p := &f.Catalog.Plugins[i]
		if p.Builtin {
			continue
		}
		users := append(slices.Collect(maps.Values(p.Users)), p.User)
		root := ""
		if slices.Contains(users, "root") {
			root = " ⚠ AS ROOT"
		}
		slices.Sort(users)
		for _, u := range slices.Compact(users) {
			if o.oldUsers[u] {
				root += " as " + u + " (⚠ this user was on the host before)"
			} else if u != "" && u != "root" {
				root += " as " + u
			}
		}
		o.say("  plugin %s (%s)%s: %s", p.ID, p.Type, root, visible(fmt.Sprintf("%q", append([]string{p.Path}, p.Args...))))
		if len(p.Env) > 0 {
			argv("⚠ its environment", p.Env)
		}
	}
	o.say("  approval level: %s. People who may approve commits that run as root:", cmp.Or(l.ApprovalLevel, config.LevelChat))
	for _, a := range l.Approvers {
		can := ""
		if a.Update {
			can += ", may update pullgate"
		}
		if a.Reboot {
			can += ", may reboot the host"
		}
		o.say("    %s: ID %s on the channel %s%s", visible(a.Name), visible(a.ID), a.Channel, can)
	}
	for _, k := range l.Passkeys {
		o.say("    a passkey of %s: %s", visible(k.Approver), visible(k.CredentialID))
	}
	if l.ChatID < 0 {
		o.say("  the questions go to the group %d: everybody in it can read them.", l.ChatID)
	}
	o.say("")
	return nil
}

// firstLoginUID is the first user ID of people: useradd --system gives a
// smaller one (UID_MIN of /etc/login.defs).
const firstLoginUID = 1000

// checkOldUsers looks at the users of the folder that are on the host
// already. The commands of the folder run as them, some before any tap, so
// the account of a person is refused.
func (o *Options) checkOldUsers() error {
	o.oldUsers = map[string]bool{}
	if o.Setup.UID != 0 {
		return nil // a test: every user is the test user
	}
	for _, n := range o.folderUsers() {
		u, err := user.Lookup(n)
		if err != nil {
			continue // it is made
		}
		if err := oldUser(n, u.Uid); err != nil {
			return err
		}
		o.oldUsers[n] = !strings.HasPrefix(n, "pullgate-")
	}
	return nil
}

func oldUser(name, uid string) error {
	if id, err := strconv.Atoi(uid); err != nil || id < 1 || id >= firstLoginUID {
		return fmt.Errorf("the folder runs commands as %s, an account with the user ID %s: only a system user (1 to %d) may run them, never the account of a person. Nothing of the folder was written. Fix: name a user of its own in the folder, like pullgate-check-NAME; this command makes it", name, uid, firstLoginUID-1)
	}
	return nil
}

// confirm asks the person at the terminal, when this run pairs nobody.
func (o *Options) confirm(ctx context.Context) error {
	if o.Commit != "" {
		return nil // readFolder compared it with the tip
	}
	_, _ = fmt.Fprint(o.Out, "Is this what you want on this host? Type yes: ")
	answer, err := readLine(ctx, o.Stdin)
	if err != nil || strings.TrimSpace(answer) != "yes" {
		return errors.New("the answer is not yes. No file of the folder was written")
	}
	return nil
}

// stillFree checks, under the lock of the write, that no other program
// wrote the config file name since compareHost looked: it is not there, or
// it is the same as in the folder.
func (o *Options) stillFree(name string) error {
	p := filepath.Join(o.EtcDir, name)
	b, err := os.ReadFile(p) //nolint:gosec // a file of root's config folder
	if errors.Is(err, fs.ErrNotExist) || err == nil && bytes.Equal(b, o.folder.Files[name]) {
		return nil
	}
	return writtenByOther(p)
}

func writtenByOther(p string) error {
	return fmt.Errorf("%s was written by another program while this ran, so it was not changed. Fix: look at who wrote it (for a key, also at its .pub file), then run this again", p)
}

// folderInstance is the instance as the other steps of bootstrap take it.
func (o *Options) folderInstance(in *hostfolder.Instance) Instance {
	r := in.Config.Repo
	return Instance{Name: in.Name, URL: r.URL, Branch: r.Branch, branchSet: true, Dir: r.Dir}
}

// folderUsers are the users of the folder but the listener user: the check
// users, the users of the channels after the first, the users of every
// [[plugin]] of the folder (doctor checks each one), and those of the
// plugins of pullgate that the folder uses.
func (o *Options) folderUsers() []string {
	f := o.folder
	var names []string
	for i := range f.Listener.Channels {
		if i > 0 {
			names = append(names, f.Listener.ChannelUser(i))
		}
	}
	plug := func(id string) {
		if p := f.Catalog.Find(id); p != nil {
			names = append(names, p.User)
			for _, u := range p.Users {
				names = append(names, u)
			}
		}
	}
	for i := range f.Catalog.Plugins {
		if p := &f.Catalog.Plugins[i]; !p.Builtin && p.Type != channel.Type {
			plug(p.ID)
		}
	}
	for i := range f.Instances {
		in := &f.Instances[i]
		names = append(names, in.Config.Commands.CheckUser)
		for _, s := range in.Config.Sinks {
			plug(s.Plugin)
		}
		if in.Recipe != nil && in.Recipe.Source != "" {
			plug(in.Recipe.Source)
		}
	}
	slices.Sort(names)
	return slices.DeleteFunc(slices.Compact(names), func(n string) bool {
		return n == "" || n == "root" || n == o.Setup.ListenerUser
	})
}

// folderRecipe downloads, checks and unpacks the recipe of an instance.
func (o *Options) folderRecipe(ctx context.Context, in *hostfolder.Instance) (*recipeRun, error) {
	r := in.Recipe
	rr := &recipeRun{src: r.Src, dir: r.Dir(o.Fetcher.Dir), workflow: r.SignerWorkflow, picks: map[string]*recipe.Instance{}}
	f := *o.Fetcher
	f.Out, f.WantSHA256, f.Workflow = o.Out, r.SHA256, r.SignerWorkflow
	f.Check = func(_ string, m *recipe.Manifest) error {
		ri, err := pick(m, Instance{Name: in.Name, From: r.RecipeInstance})
		rr.picks[in.Name] = ri
		return err
	}
	if id := r.Src.SourceID(); id != source.GitHub {
		// The catalog of the folder: the same bytes become the catalog of
		// the host. No plugin runs as the listener or a check user.
		rules := plugin.Rules{ListenerUser: o.Setup.ListenerUser, SameUserOK: o.Setup.UID != 0}
		for i := range o.folder.Instances {
			rules.Others = append(rules.Others, o.folder.Instances[i].Config.Commands.CheckUser)
		}
		if err := source.CheckCatalog(o.folder.Catalog, rules, id); err != nil {
			return nil, err
		}
		if e := o.folder.Catalog.Find(id); e.Builtin {
			return rr, o.fetchFolder(ctx, &f, rr)
		}
		f.Source = &plugin.Caller{Catalog: o.folder.Catalog, UID: o.Setup.UID, Version: o.Version, Rules: rules}
	}
	return rr, o.fetchFolder(ctx, &f, rr)
}

func (o *Options) fetchFolder(ctx context.Context, f *recipe.Fetcher, rr *recipeRun) error {
	res, err := f.FetchSource(ctx, rr.src)
	rr.res = res
	return err
}

// pairFolder reads the token, and pairs the owner: the person at the
// terminal must be an approver of the folder. So whoever can push to the
// repo cannot give a new host to an account of their own. Then it writes
// listener.toml and bot-token.
func (o *Options) pairFolder(ctx context.Context) error {
	l := o.folder.Listener
	first := l.Channels[0]
	token, tg, bot, err := o.openBot(ctx)
	if err != nil {
		return err
	}
	o.say("If something above is wrong, stop now with Ctrl-C. The code below confirms it.")
	owner, chat, err := o.pair(ctx, tg, bot)
	if err != nil {
		return err
	}
	a, ok := l.UpdateApprover(first.Name, strconv.FormatInt(owner, 10))
	if !ok {
		return fmt.Errorf("the code came from the Telegram ID %d, which is no [[approver]] with update = true on the channel %s in the folder. No config was written. Fix: if this is your ID, correct %s in the repo; if you do not know who wrote the other ID, find out before you go on", owner, first.Name, hostfolder.ListenerFile)
	}
	if l.ChatID > 0 && l.ChatID != chat {
		return fmt.Errorf("the code came from the chat %d, but the folder has chat_id %d, the private chat of somebody else. No config was written. Fix: correct chat_id in %s of the repo", chat, l.ChatID, hostfolder.ListenerFile)
	}
	gid, err := o.listenerGID()
	if err != nil {
		return err
	}
	if err := o.trackWrite(ctx, func(entries map[string]string) error {
		b := o.folder.Files[hostfolder.ListenerFile]
		if err := o.stillFree(hostfolder.ListenerFile); err != nil {
			return err
		}
		h, err := owned.ListenerHash(b)
		if err != nil {
			return err
		}
		if err := writeOwned(o.listenerPath(), b, 0o640, gid); err != nil {
			return err
		}
		data := []byte(token + "\n")
		if err := state.WriteFileAtomic(filepath.Join(o.EtcDir, tokenFile), data, 0o600); err != nil {
			return err
		}
		entries[hostfolder.ListenerFile], entries[tokenFile] = h, owned.Hash(data)
		return nil
	}); err != nil {
		return err
	}
	o.say("Paired with %s. Wrote %s from the folder, and %s.", a.Name, o.listenerPath(), filepath.Join(o.EtcDir, tokenFile))
	o.chat = &ownerChat{tg: tg, id: chat}
	_, _ = tg.SendMessage(ctx, chat, "✅ pullgate bootstrap: this chat is paired. The host is set up from its repo.", nil, 0)
	return nil
}

// openBot reads the token and checks it with getMe.
func (o *Options) openBot(ctx context.Context) (token string, tg *telegram.Client, name string, err error) {
	if token, err = o.readToken(ctx); err != nil {
		return "", nil, "", err
	}
	tg = telegram.New(o.APIURL, token)
	me, err := tg.GetMe(ctx)
	if err != nil {
		return "", nil, "", fmt.Errorf("check the token with getMe: %w. Fix: copy the token from BotFather again", err)
	}
	if o.APIURL != DefaultAPI {
		o.say("WARNING: the Bot API is %s, not %s. That server sees the token and every tap. Use it only for tests.", o.APIURL, DefaultAPI)
	}
	o.say("The token works: the bot is @%s.", me.Username)
	return token, tg, me.Username, nil
}

// folderKeys makes every missing deploy key and known hosts file, lists
// the keys, and then waits until git can read each repo. repoKey is the
// key of the host repo: an instance of the same repo gets a copy, so the
// owner adds one key.
func (o *Options) folderKeys(ctx context.Context, repoKey string) error {
	done := map[string]bool{}
	for i, in := range o.Instances {
		fi := &o.folder.Instances[i]
		hosts := folderHosts(fi)
		if hosts == nil {
			continue
		}
		if key := fi.Config.Repo.DeployKey; !done[key] && filepath.Dir(key) == filepath.Clean(o.EtcDir) {
			done[key] = true
			_, err := os.Lstat(key)
			missing := errors.Is(err, fs.ErrNotExist)
			if missing && repoKey != "" && sameRepo(in.URL, o.hostRepo.URL) {
				if err := o.copyKey(ctx, repoKey, key); err != nil {
					return err
				}
				o.say("Instance %s: it is in the host repo, so %s is a copy of its key. No key needs to be added for it.", in.Name, key)
			} else if missing {
				if err := o.deployKey(ctx, in, key); err != nil {
					return err
				}
			}
		}
		kh := fi.Config.Repo.KnownHosts
		if b, err := os.ReadFile(kh); err == nil && bytes.Equal(b, hosts) { //nolint:gosec // a file in root's config folder, compared above
			continue
		}
		if err := o.trackWrite(ctx, func(entries map[string]string) error {
			if b, err := os.ReadFile(kh); !errors.Is(err, fs.ErrNotExist) && !bytes.Equal(b, hosts) { //nolint:gosec // as above
				return writtenByOther(kh)
			}
			entries[filepath.Base(kh)] = owned.Hash(hosts)
			return state.WriteFileAtomic(kh, hosts, 0o600)
		}); err != nil {
			return err
		}
		fps, err := gitx.Fingerprints(string(hosts))
		if err != nil {
			return err
		}
		o.say("Instance %s: wrote the host keys %s. Compare them with the fingerprints that the git host publishes:\n    %s", in.Name, kh, strings.Join(fps, "\n    "))
	}
	for i, in := range o.Instances {
		r := o.folder.Instances[i].Config.Repo
		if err := o.waitRemote(ctx, in, r.DeployKey, r.KnownHosts); err != nil {
			return err
		}
	}
	return nil
}

// sameRepo reports whether two urls name one repo.
func sameRepo(a, b string) bool {
	g := config.GitHubRepoOf(a)
	return a == b || (g != "" && strings.EqualFold(g, config.GitHubRepoOf(b)))
}

// copyKey copies a deploy key and its public line.
func (o *Options) copyKey(ctx context.Context, from, to string) error {
	return o.trackWrite(ctx, func(entries map[string]string) error {
		if exists(to) {
			return writtenByOther(to)
		}
		if err := checkSharedKey(from); err != nil {
			return err
		}
		pub, err := publicKey(from)
		if err != nil {
			return fmt.Errorf("read the public key: %w. Fix: as root, run ssh-keygen -y -f %s > %s.pub, then run this again", err, from, from)
		}
		b, err := os.ReadFile(from) //nolint:gosec // checked just above
		if err != nil {
			return err
		}
		// The same .pub is there when a run stopped between the two files.
		if old, err := os.ReadFile(to + ".pub"); !errors.Is(err, fs.ErrNotExist) && string(old) != pub+"\n" { //nolint:gosec // a public key
			return writtenByOther(to)
		}
		if err := state.WriteFileAtomic(to+".pub", []byte(pub+"\n"), 0o644); err != nil {
			return err
		}
		if err := state.WriteFileAtomic(to, b, 0o600); err != nil {
			return err
		}
		entries[filepath.Base(to)] = owned.Hash(b)
		return nil
	})
}

// writeFolderInstance writes what is missing on the host: NAME.toml as it is in
// the folder, with its mode for doctor, and NAME.recipe, the record of rr. Both
// are compared again first, under one lock, so they stay of one version. A record
// that is there matches the folder (compareHost) and stays as it is, with the
// manager of the instance.
func (o *Options) writeFolderInstance(ctx context.Context, in *hostfolder.Instance, rr *recipeRun, pending map[string]bool) error {
	file := in.Name + ".toml"
	if !pending[file] && rr == nil {
		return nil
	}
	return o.withUpdateLock(ctx, func() error {
		if err := o.instanceSame(in.Name, pending); err != nil {
			return err
		}
		if pending[file] {
			if err := o.trackLocked(func(entries map[string]string) error {
				if err := state.WriteFileAtomic(o.instanceConfig(in.Name), o.folder.Files[file], 0o600); err != nil {
					return err
				}
				entries[file] = in.Config.Mode
				return nil
			}); err != nil {
				return err
			}
			o.say("Instance %s: wrote %s from the folder.", in.Name, o.instanceConfig(in.Name))
		}
		if rr == nil || o.folderRecords[in.Name] != nil {
			return nil
		}
		return o.writeRecord(in.Name, rr)
	})
}

// instanceSame checks, under the lock of the write, that no other program (a
// recipe update, a bootstrap) wrote the config or the recipe record of the
// instance since compareHost looked.
func (o *Options) instanceSame(name string, pending map[string]bool) error {
	if err := o.stillFree(name + ".toml"); err != nil {
		return err
	}
	if p := o.instanceConfig(name); !pending[name+".toml"] && !exists(p) {
		return writtenByOther(p)
	}
	p := recipe.RecordPath(o.EtcDir, name)
	was := o.folderRecords[name]
	now, err := recipe.ReadInstanceRecord(p)
	if errors.Is(err, fs.ErrNotExist) && was == nil {
		return nil
	}
	if err != nil || was == nil || *now != *was {
		return writtenByOther(p)
	}
	return nil
}

// folderUnits are the units that only some hosts need: those to enable and
// start, and those to enable only (the health check after a boot).
func (o *Options) folderUnits() (now, later []string) {
	if o.folder == nil {
		return nil, nil
	}
	for i, ch := range o.folder.Listener.Channels {
		if i > 0 { // it pulls in pullgate-channel-wake.timer
			now = append(now, "pullgate-channel@"+ch.Name+".service")
		}
	}
	for i := range o.folder.Instances {
		in := &o.folder.Instances[i]
		if len(in.Config.Commands.Drift) > 0 {
			now = append(now, "pullgate-drift@"+in.Name+".timer")
		}
		if len(in.Config.Commands.Reboot) > 0 {
			later = append(later, "pullgate-boot@"+in.Name+".service")
		}
	}
	return now, later
}
