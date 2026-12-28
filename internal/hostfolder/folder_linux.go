// Package hostfolder reads the folder of a git repo that holds the config
// of pullgate on one host (DESIGN.md section 35): listener.toml,
// plugins.toml, and NAME.toml, NAME.recipe.toml and NAME.known_hosts of
// each instance. It checks the files with the parsers that the host uses,
// and refuses a file that seems to hold a secret. It has no side effects.
package hostfolder

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/code6x/pullgate/internal/channel"
	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/recipe"
	"github.com/code6x/pullgate/internal/sink"
	_ "github.com/code6x/pullgate/internal/sink/firstparty" // the plugins that pullgate ships
	"github.com/code6x/pullgate/internal/source"

	"golang.org/x/sys/unix"
)

// The names of the files.
const (
	ListenerFile     = "listener.toml"
	RecipeSuffix     = ".recipe.toml"
	KnownHostsSuffix = ".known_hosts"
	ReadmeFile       = "README.md"
)

// The limits of a folder.
const (
	MaxFile  = 64 << 10
	MaxFiles = 256
)

// EtcDir is the config folder of the host, for the errors of the parsers.
const EtcDir = "/etc/pullgate"

// Options change the checks.
type Options struct {
	// Test is only for tests: it allows a recipe on http://127.0.0.1:PORT,
	// spool_dir and
	// state_file in listener.toml, other test servers, and paths in /tmp.
	Test bool
	// SameUserOK lets the listener user be a check user too. Only for
	// tests not run as root, where every user is the test user.
	SameUserOK bool
	// EtcDir is the config folder of the host; "" is the default.
	EtcDir string
	// RecipeDir is the folder of the recipes; "" is recipe.DefaultDir.
	RecipeDir string
}

// Instance is one instance of the folder.
type Instance struct {
	Name   string
	Config *config.Instance
	// Recipe is NAME.recipe.toml; nil when there is none.
	Recipe *Recipe
	// KnownHosts is the text of NAME.known_hosts; nil when there is none.
	KnownHosts []byte
}

// Folder is a folder that passed every check.
type Folder struct {
	Listener  *config.Listener
	Catalog   *plugin.Catalog
	Instances []Instance // in the order of listener.toml
	// Files are the files as they are in the folder, by name.
	Files map[string][]byte
	// Notes are lines about settings that are allowed, but weaken the gate.
	Notes []string
}

// ReadDir reads the files of the folder dir: only regular files, no link
// and no other folder, at most MaxFiles of at most MaxFile bytes.
func ReadDir(dir string) (map[string][]byte, error) {
	d, err := os.OpenFile(filepath.Clean(dir), os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open the folder: %w. Fix: give the folder with listener.toml (a folder, not a link)", err)
	}
	defer func() { _ = d.Close() }()
	names, err := d.Readdirnames(MaxFiles + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read the folder %s: %w", dir, err)
	}
	if len(names) > MaxFiles {
		return nil, fmt.Errorf("the folder %s has more than %d files. Fix: keep only the config of one host in it", dir, MaxFiles)
	}
	files := map[string][]byte{}
	for _, n := range names {
		b, err := readFile(d, n)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", n, err)
		}
		files[n] = b
	}
	return files, nil
}

// readFile reads the file name of the open folder d.
func readFile(d *os.File, name string) ([]byte, error) {
	fd, err := unix.Openat(int(d.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, errors.New("it is a link. Fix: put the file itself in the folder")
	}
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file. Fix: keep only files in the folder, and no folder below it")
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxFile {
		return nil, fmt.Errorf("it is larger than %d bytes. Fix: make it smaller", MaxFile)
	}
	return b, nil
}

// kind splits a file name into the instance and what the file is.
// ok is false for a file that does not belong in the folder.
func kind(file string) (name, what string, ok bool) {
	switch file {
	case ListenerFile, plugin.File, ReadmeFile:
		return "", file, true
	}
	for _, s := range []string{RecipeSuffix, KnownHostsSuffix, ".toml"} {
		if n, cut := strings.CutSuffix(file, s); cut {
			return n, s, config.ValidName(n) && !config.ReservedName(n)
		}
	}
	return "", "", false
}

// Parse checks the files of a folder. It returns every problem that it
// finds, not only the first one; the Folder is nil when there is one.
// No problem holds a value that seems to be a secret.
func Parse(files map[string][]byte, o Options) (*Folder, []error) {
	if o.EtcDir == "" {
		o.EtcDir = EtcDir
	}
	if o.RecipeDir == "" {
		o.RecipeDir = recipe.DefaultDir
	}
	var errs []error
	var hide []string
	order := slices.Sorted(maps.Keys(files))
	// The secrets first: the parsers show some values in their errors, so
	// no parser runs while a file may hold one.
	for _, n := range order {
		if _, _, ok := kind(n); !ok {
			errs = append(errs, fmt.Errorf("%q does not belong in the folder. Fix: remove it; the folder holds only %s, %s, NAME.toml, NAME%s, NAME%s (NAME: [a-z0-9][a-z0-9-]{0,31}) and %s", n, ListenerFile, plugin.File, RecipeSuffix, KnownHostsSuffix, ReadmeFile))
			continue
		}
		e, h := secrets(n, files[n], o)
		errs, hide = append(errs, e...), append(hide, h...)
	}
	if len(errs) > 0 {
		return nil, errs
	}
	// What the scan let pass may still be a secret in a form that it does
	// not know: no error shows it.
	f, errs := parse(files, order, o)
	for i := range errs {
		errs[i] = redact(errs[i], hide)
	}
	return f, errs
}

// parse is Parse after the scan for secrets.
func parse(files map[string][]byte, order []string, o Options) (*Folder, []error) {
	var errs []error
	bad := func(file, format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s: %w", file, fmt.Errorf(format, a...)))
	}

	f := &Folder{Files: files}
	var err error
	if b, ok := files[ListenerFile]; !ok {
		bad(ListenerFile, "it is missing. Fix: copy %s of the host into the folder", filepath.Join(EtcDir, ListenerFile))
	} else if f.Listener, err = config.ParseListener(ListenerFile, b); err != nil {
		errs = append(errs, err)
	} else {
		if f.Listener.Legacy {
			bad(ListenerFile, "it has the old keys owner_id, chat_id, api_url or token_file. Fix: write the [[channel]] and [[approver]] that pullgate doctor prints for them")
		}
		if !o.Test {
			for _, k := range []string{"spool_dir", "state_file"} {
				if defined(b, k) {
					bad(ListenerFile, "%s: the units of pullgate need the default. Fix: remove the key", k)
				}
			}
		}
	}
	if f.Catalog, err = plugin.Parse(plugin.File, files[plugin.File], plugin.Builtins); err != nil {
		errs = append(errs, err)
	}

	insts := map[string]*Instance{}
	for _, n := range order {
		if name, what, _ := kind(n); what == ".toml" {
			c, err := config.Parse(n, name, files[n])
			if err != nil {
				errs = append(errs, err)
				c = nil
			}
			insts[name] = &Instance{Name: name, Config: c}
		}
	}
	for _, n := range order {
		name, what, _ := kind(n)
		if what != RecipeSuffix && what != KnownHostsSuffix {
			continue
		}
		in := insts[name]
		if in == nil {
			bad(n, "there is no %s.toml. Fix: add it, or remove this file", name)
			continue
		}
		if what == RecipeSuffix {
			if in.Recipe, err = parseRecipe(n, files[n], o); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if _, err := gitx.Fingerprints(string(files[n])); err != nil {
			bad(n, "%w. Fix: write the lines of ssh-keyscan HOST, after you compared the fingerprints with the ones that the git host publishes", err)
		}
		in.KnownHosts = files[n]
	}
	if len(errs) > 0 {
		return nil, errs // the checks below need every file
	}
	errs = append(errs, f.checkHost(insts, o)...)
	for _, n := range slices.Sorted(maps.Keys(insts)) {
		errs = append(errs, f.checkInstance(insts[n], o)...)
	}
	if len(errs) > 0 {
		return nil, errs
	}
	for _, n := range f.Listener.Instances {
		f.Instances = append(f.Instances, *insts[n])
	}
	return f, nil
}

// checkHost checks what listener.toml and plugins.toml say together with
// the instances.
func (f *Folder) checkHost(insts map[string]*Instance, o Options) []error {
	var errs []error
	l := f.Listener
	seen := map[string]bool{}
	for _, n := range l.Instances {
		if seen[n] {
			errs = append(errs, fmt.Errorf("%s: instances: %s is listed twice. Fix: list it once", ListenerFile, n))
		} else if insts[n] == nil {
			errs = append(errs, fmt.Errorf("%s: instances: there is no %s.toml. Fix: add the file, or remove the name", ListenerFile, n))
		}
		seen[n] = true
	}
	for _, n := range slices.Sorted(maps.Keys(insts)) {
		if !seen[n] {
			errs = append(errs, fmt.Errorf("%s.toml: %s does not list it in instances. Fix: add %q there, or remove the file", n, ListenerFile, n))
		}
	}
	first := map[string]string{} // the folder of a recipe: the first instance of it
	for _, n := range slices.Sorted(maps.Keys(insts)) {
		r := insts[n].Recipe
		if r == nil {
			continue
		}
		dir := r.Dir(o.RecipeDir)
		if a := first[dir]; a == "" {
			first[dir] = n
		} else if !r.sameUnpack(insts[a].Recipe) {
			errs = append(errs, fmt.Errorf("%s%s: it is another recipe of %s v%s than %s%s. A host keeps one recipe of a project and version, in %s, so bootstrap could not set up both. Fix: use another version for one of them", n, RecipeSuffix, r.Src.Slug(), r.Src.Version, a, RecipeSuffix, dir))
		}
	}
	for i, ch := range l.Channels {
		if err := plugin.ChannelEntry(f.Catalog, ch); err != nil {
			errs = append(errs, fmt.Errorf("%s: channel %s: %w", ListenerFile, ch.Name, err))
			continue
		}
		if i > 0 {
			continue // channel-exec gives it the user of its [[channel]]
		}
		p := f.Catalog.Find(ch.Plugin)
		for _, op := range []string{plugin.Describe, channel.OpServe} {
			if u := p.UserOf(op); u != l.ChannelUser(0) {
				errs = append(errs, fmt.Errorf("%s: the channel %s runs as the listener user %s, but the plugin %s runs %s as %s. Fix: set user = %q for this plugin in %s, without users, or change [updates] listener_user", ListenerFile, ch.Name, l.ChannelUser(0), p.ID, op, u, l.ChannelUser(0), plugin.File))
			}
		}
	}
	// A plugin gets the secrets of its own user: so it runs neither as the
	// listener, who holds the token, nor as a check user, who runs code of
	// a commit before the tap. Root checks the same again at each call.
	taken := map[string]string{}
	for i, ch := range l.Channels {
		taken[l.ChannelUser(i)] = "the user of the channel " + ch.Name
	}
	taken[l.Updates.ListenerUser] = "the listener user"
	for _, n := range slices.Sorted(maps.Keys(insts)) {
		taken[insts[n].Config.Commands.CheckUser] = "the check user of " + n
	}
	for _, p := range f.Catalog.Plugins {
		if p.Type == channel.Type {
			continue
		}
		users := append(slices.Collect(maps.Values(p.Users)), p.User)
		slices.Sort(users)
		for _, u := range slices.Compact(users) {
			if who := taken[u]; who != "" {
				errs = append(errs, fmt.Errorf("%s: %s runs as %s, which is %s. Fix: give the plugin a user of its own", plugin.File, p.ID, u, who))
			}
		}
	}
	if !o.Test {
		test := func(key string) {
			errs = append(errs, fmt.Errorf("%s: %s: it names a test server. Fix: remove the key", ListenerFile, key))
		}
		if l.Updates.TestServer != "" {
			test("[updates] test_server")
		}
		if l.Add.TestServer {
			test("[add] test_server")
		}
		for _, ch := range l.Channels {
			if u, _ := ch.Settings["api_url"].(string); strings.HasPrefix(strings.ToLower(u), "http://") {
				test("channel " + ch.Name + ", api_url")
			}
		}
	}
	host := [][]string{l.Reboot.Command}
	if l.HostCheck != nil {
		host = append(host, l.HostCheck.Command)
	}
	inRecipe := func(p string) bool {
		return slices.ContainsFunc(slices.Collect(maps.Values(insts)), func(in *Instance) bool {
			return in.Recipe != nil && within(in.Recipe.Dir(o.RecipeDir), p)
		})
	}
	const why = "a file of a recipe that no NAME" + RecipeSuffix + " names, so nothing would install it. Fix: write the project and version of a recipe of this folder"
	for _, argv := range host {
		for i, a := range argv {
			for _, p := range recipePaths(a, isScript(argv, i), o) {
				if !inRecipe(p) {
					errs = append(errs, fmt.Errorf("%s: the command of [host_check] or [reboot] has %q, %s", ListenerFile, p, why))
				}
			}
		}
	}
	for _, e := range f.Catalog.Plugins {
		for _, p := range recipePaths(e.Path, false, o) {
			if !e.Builtin && !inRecipe(p) {
				errs = append(errs, fmt.Errorf("%s: %s: path is %q, %s", plugin.File, e.ID, p, why))
			}
		}
	}
	return errs
}

// recipePaths are the paths in the folder of the recipes that an argument
// holds, also as --lib=PATH. In a script, a space ends a path.
func recipePaths(arg string, script bool, o Options) []string {
	// As the system reads a path: /a//b and /a/./b are /a/b.
	forms := []string{sameRE.ReplaceAllString(arg, "/"), filepath.Clean(arg)}
	if _, v, ok := strings.Cut(arg, "="); ok {
		forms = append(forms, filepath.Clean(v))
	}
	ends := ":,"
	if script || !pathArgRE.MatchString(arg) || strings.ContainsAny(arg, ";&|<>$\n") || strings.Contains(arg, " "+o.RecipeDir) { // a script too
		ends += "}" + scriptEnds
	}
	var out []string
	for _, a := range forms {
		for {
			i := strings.Index(a, o.RecipeDir+"/")
			if i < 0 {
				break
			}
			a = a[i:]
			end := strings.IndexAny(a, ends)
			if end < 0 {
				end = len(a)
			}
			if p := a[:end]; !slices.Contains(out, p) {
				out = append(out, p)
			}
			a = a[len(o.RecipeDir):]
		}
	}
	return out
}

// pathArgRE is an argument that is a path, or --name=PATH.
var pathArgRE = regexp.MustCompile(`^(?:[A-Za-z0-9_-]+=)?/`)

var sameRE = regexp.MustCompile(`/(?:\.?/)+`)

// checkInstance checks one instance with the rest of the folder.
func (f *Folder) checkInstance(in *Instance, o Options) []error {
	var errs []error
	c, l := in.Config, f.Listener
	bad := func(key, format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s.toml: %s: %w", in.Name, key, fmt.Errorf(format, a...)))
	}
	if _, err := config.ApprovalFor(c, l); err != nil {
		errs = append(errs, err)
	}
	if c.Listener.User != l.Updates.ListenerUser {
		bad("[listener] user", "%q, but %s has the listener user %q. Fix: remove the key, or write the same user", c.Listener.User, ListenerFile, l.Updates.ListenerUser)
	}
	if u := c.Commands.CheckUser; o.SameUserOK && u == l.Updates.ListenerUser {
		// a test
	} else if u == l.Updates.ListenerUser {
		bad("[commands] check_user", "%s is the listener user; a check that is taken over could write approvals. Fix: use a user of its own, like pullgate-check-%s", u, in.Name)
	} else if ch, ok := l.ChannelOfUser(u); ok {
		bad("[commands] check_user", "%s is the user of the channel %s; a check that is taken over could write approvals. Fix: use a user of its own, like pullgate-check-%s", u, ch, in.Name)
	}
	if m := c.Instances; m != nil && m.TestServer && !o.Test {
		bad("[instances] test_server", "it allows a test server. Fix: remove the key")
	}
	if r := in.Recipe; r != nil && r.Source != "" {
		if e := f.Catalog.Find(r.Source); e == nil || e.Type != source.Type {
			errs = append(errs, fmt.Errorf("%s%s: source: %s is not a release source of %s. Fix: add a [[plugin]] with this id and type = %q, or correct the id", in.Name, RecipeSuffix, r.Source, plugin.File, source.Type))
		}
	}
	kh := filepath.Join(o.EtcDir, in.Name+KnownHostsSuffix)
	local, _ := gitx.LocalPath(c.Repo.URL)
	switch {
	case local != "":
		if in.KnownHosts != nil {
			bad("[repo] url", "a local repo has no host keys. Fix: remove %s%s", in.Name, KnownHostsSuffix)
		}
	case c.Repo.DeployKey == "" || c.Repo.KnownHosts == "":
		bad("[repo]", "an ssh url needs deploy_key and known_hosts. Fix: set both, like %q and %q", filepath.Join(o.EtcDir, in.Name+".key"), kh)
	case c.Repo.KnownHosts != kh:
		bad("[repo] known_hosts", "it is not %s, the file that pullgate makes for this instance. Fix: write that path", kh)
	case !gitx.SafePath(c.Repo.DeployKey), filepath.Dir(c.Repo.DeployKey) == filepath.Clean(o.EtcDir) && !strings.HasSuffix(c.Repo.DeployKey, ".key"):
		bad("[repo] deploy_key", "it is not a path of A-Za-z0-9._/- to a key file. Fix: write a path like %s", filepath.Join(o.EtcDir, in.Name+".key"))
	default:
		host, err := gitx.SSHHost(c.Repo.URL)
		if err != nil {
			bad("[repo] url", "%w", err)
		} else if host != "github.com" && in.KnownHosts == nil {
			bad("[repo] url", "pullgate knows the host keys of github.com only. Fix: add %s%s with the lines of ssh-keyscan for %s, after you compared the fingerprints with the ones that the git host publishes", in.Name, KnownHostsSuffix, host)
		} else if in.KnownHosts != nil && !gitx.KnowsHost(string(in.KnownHosts), c.Repo.URL) {
			errs = append(errs, fmt.Errorf("%s%s: it has no line for %s, the host of [repo] url. Fix: add the lines of ssh-keyscan for it, after you compared the fingerprints with the ones that the git host publishes", in.Name, KnownHostsSuffix, host))
		}
	}
	for i, s := range c.Sinks {
		if u, _ := s.Settings["api_url"].(string); strings.HasPrefix(strings.ToLower(u), "http://") && !o.Test {
			bad(fmt.Sprintf("sink %d (%s), api_url", i+1, s.Name), "it names a test server. Fix: remove the key")
		}
		e := f.Catalog.Find(s.Plugin)
		switch {
		case e == nil:
			bad(fmt.Sprintf("sink %d, plugin", i+1), "%s is not a plugin of pullgate, and not in %s. Fix: add a [[plugin]] with this id, or correct the id", s.Plugin, plugin.File)
		case e.Type != sink.Type:
			bad(fmt.Sprintf("sink %d, plugin", i+1), "%s is a %s, not a sink. Fix: name a sink", s.Plugin, e.Type)
		}
	}
	errs = append(errs, f.checkRecipeDir(in, o)...)
	if c.Mode == config.ModeAuto {
		f.Notes = append(f.Notes, fmt.Sprintf("%s.toml: mode = \"auto\": every new commit is applied as root with no tap", in.Name))
	}
	if len(c.Watch.Paths) == 0 {
		f.Notes = append(f.Notes, fmt.Sprintf("%s.toml: [watch] paths is empty: no changed path gets a warning in the question", in.Name))
	}
	return errs
}

// checkRecipeDir: each path of a command in the folder of the recipes is
// in the folder of the recipe of this instance. Else a change of the
// version in one of the two files would run the old scripts, or none.
func (f *Folder) checkRecipeDir(in *Instance, o Options) []error {
	var errs []error
	c := in.Config.Commands
	used := false
	for _, cmd := range []struct {
		key  string
		argv []string
	}{{"check", c.Check}, {"summary", c.Summary}, {"apply", c.Apply}, {"health", c.Health}, {"drift", c.Drift}, {"reboot", c.Reboot}} {
		for i, a := range cmd.argv {
			for _, p := range recipePaths(a, isScript(cmd.argv, i), o) {
				if in.Recipe == nil {
					errs = append(errs, fmt.Errorf("%s.toml: [commands] %s: %q is a file of a recipe, but there is no %s%s, so nothing would install it. Fix: add that file", in.Name, cmd.key, p, in.Name, RecipeSuffix))
				} else if want := in.Recipe.Dir(o.RecipeDir); !within(want, p) {
					errs = append(errs, fmt.Errorf("%s.toml: [commands] %s: %q is not in %s, the folder of the recipe in %s%s. Fix: write the same project and version in both files", in.Name, cmd.key, p, want, in.Name, RecipeSuffix))
				}
				used = true
			}
		}
	}
	if in.Recipe != nil && !used {
		f.Notes = append(f.Notes, fmt.Sprintf("%s%s: no command of %s.toml is in the folder of this recipe", in.Name, RecipeSuffix, in.Name))
	}
	return errs
}

// within reports whether path is dir or below it, as the system reads it.
func within(dir, path string) bool {
	path = filepath.Clean(path)
	return path == dir || strings.HasPrefix(path, dir+"/")
}
