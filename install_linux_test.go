package pullgate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tests of install.sh run it with /bin/sh against fakes, and never use
// the network:
//
//   - a fake curl, first in PATH, serves https://HOST/PATH from the file
//     web/HOST/PATH of the test, and writes down each call;
//   - a fake uname says which system and CPU this is;
//   - a fake gh, given with --gh, writes down its arguments and its
//     environment, and says that the attestation is valid or not;
//   - a fake pullgate in each tarball prints a version.
//
// After a run that fails, the bin directory must be as before, and the
// temporary directory of the script must be gone.
//
// As root, the script runs only the programs of the system, so the fakes
// in PATH would not count, and curl would use the network. So these tests
// do not run as root. The checks that only root makes are tested with the
// functions of the script (TestInstallChecksAsRoot).

// Paths on the fake GitHub, without "https://".
const (
	latestPath  = "api.github.com/repos/code6x/pullgate/releases/latest"
	tagPath     = "api.github.com/repos/code6x/pullgate/releases/tags/v" // and VERSION
	releasePath = "github.com/code6x/pullgate/releases/download/v"       // and VERSION/FILE
	ghPath      = "github.com/cli/cli/releases/download/v"               // and VERSION/FILE
)

// certIdentity is the identity of the release workflow (docs/releasing.md).
const certIdentity = "https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main"

// tokenVars are the variables that must not reach gh.
var tokenVars = []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_HOST", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"}

// unsafeVars are variables that change what the programs of the script do.
// The script removes them (clean_env). loaderVars are on the list of the
// script too, but the dynamic loader and libc would act on the made-up
// values here, so only TestInstallCleansTheEnvironment sets them.
var unsafeVars = []string{"GZIP", "POSIXLY_CORRECT", "CURL_HOME", "CURL_CA_BUNDLE", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"SSLKEYLOGFILE", "OPENSSL_CONF", "OPENSSL_MODULES", "OPENSSL_ENGINES", "LD_LIBRARY_PATH", "GCONV_PATH", "CDPATH",
	"HOSTALIASES", "RES_OPTIONS", "LOCALDOMAIN", "GODEBUG", "GH_DEBUG", "GH_PAGER", "PAGER", "GH_BROWSER", "BROWSER"}

// loaderVars change what the dynamic loader and libc do in each program.
var loaderVars = []string{"LD_PRELOAD", "LD_AUDIT", "LD_DEBUG", "LD_DEBUG_OUTPUT", "LD_PROFILE", "LD_PROFILE_OUTPUT",
	"GLIBC_TUNABLES", "MALLOC_TRACE", "MALLOC_CHECK_", "MALLOC_PERTURB_"}

// The size limits of the downloads in install.sh.
const (
	maxSmall = "1048576"  // the answer of the API, SHA256SUMS, the bundle
	maxBig   = "67108864" // the tarballs
)

const fakeCurl = `#!/bin/sh
# A fake curl. It serves https://HOST/PATH from $FAKE_WEB/HOST/PATH into the
# file of --output, at most --max-filesize bytes. It writes down its
# arguments: one call, one line. With --config -, it reads the config from
# its standard input. For each call it writes to $FAKE_LOGS/curl-auth the
# URL and the value of the Authorization header of the config, or "none".
# For --version, it prints the version $FAKE_CURL_VERSION (default 8.5.0)
# and writes down only that it ran.
if [ "$1" = -q ] && [ "$2" = --version ]; then
	echo version >>"$FAKE_LOGS/curl-version"
	echo "curl ${FAKE_CURL_VERSION:-8.5.0} (x86_64-pc-linux-gnu) libcurl/${FAKE_CURL_VERSION:-8.5.0}"
	exit 0
fi
printf '%s\n' "$*" >>"$FAKE_LOGS/curl"
out=
max=
url=
config=
while [ "$#" -gt 0 ]; do
	case $1 in
	--output)
		out=$2
		shift
		;;
	--max-filesize)
		max=$2
		shift
		;;
	--config)
		config=$2
		shift
		;;
	esac
	url=$1
	shift
done
auth=none
if [ "$config" = - ]; then
	while IFS= read -r line; do
		case $line in
		'header = "Authorization: '*'"')
			auth=${line#'header = "Authorization: '}
			auth=${auth%'"'}
			;;
		*)
			echo "fake curl: an unknown line in the config" >&2
			exit 2
			;;
		esac
	done
elif [ -n "$config" ]; then
	echo "fake curl: a config that is not on stdin" >&2
	exit 2
fi
printf '%s %s\n' "$url" "$auth" >>"$FAKE_LOGS/curl-auth"
case $url in
https://*) ;;
*)
	echo "fake curl: not HTTPS: $url" >&2
	exit 1
	;;
esac
file=$FAKE_WEB/${url#https://}
if [ ! -f "$file" ]; then
	echo "curl: (22) The requested URL returned error: 404" >&2
	exit 22
fi
if [ -n "$max" ] && [ "$(wc -c <"$file")" -gt "$max" ]; then
	echo "curl: (63) Maximum file size exceeded" >&2
	exit 63
fi
cp "$file" "$out"
`

const fakeUname = `#!/bin/sh
# A fake uname: the system and the CPU of the test.
case $1 in
-s) echo "${FAKE_UNAME_S:-Linux}" ;;
-m) echo "${FAKE_UNAME_M:-x86_64}" ;;
*) exit 1 ;;
esac
`

const fakeGh = `#!/bin/sh
# A fake gh. It writes down each call, one a line, its own path, and the
# environment of each kind of call. For --version, it prints the version
# $FAKE_GH_VERSION, or exits with $FAKE_GH_VERSION_EXIT. For attestation
# verify, it writes down its arguments, keeps a copy of the file and of the
# bundle to check, and exits with $FAKE_GH_EXIT. With $FAKE_GH_WAIT, it
# makes that file instead, and waits.
printf '%s\n' "$*" >>"$FAKE_LOGS/gh"
printf '%s\n' "$0" >"$FAKE_LOGS/gh-path"
env >"$FAKE_LOGS/gh-env-$1"
if [ "$1" = --version ]; then
	if [ -n "${FAKE_GH_VERSION_EXIT:-}" ]; then
		exit "$FAKE_GH_VERSION_EXIT"
	fi
	echo "gh version ${FAKE_GH_VERSION:-2.102.0} (2026-09-30)"
	echo "https://github.com/cli/cli/releases/tag/v${FAKE_GH_VERSION:-2.102.0}"
	exit 0
fi
printf '%s\n' "$@" >"$FAKE_LOGS/gh-args"
cp "$3" "$FAKE_LOGS/gh-file" || exit 2
cp "$5" "$FAKE_LOGS/gh-bundle" || exit 2
if [ -n "${FAKE_GH_WAIT:-}" ]; then
	: >"$FAKE_GH_WAIT"
	exec sleep 60
fi
exit "${FAKE_GH_EXIT:-0}"
`

// fakePullgate returns a fake pullgate. "pullgate version" prints the
// lines. The note tells copies apart, such as the CPU of a tarball. Each
// run writes the note to $FAKE_LOGS/pullgate-runs, its environment to
// $FAKE_LOGS/pullgate-env, and the note and the directory of the file to
// $FAKE_LOGS/pullgate-dirs, so a test can see which copies ran, and where.
func fakePullgate(note string, lines ...string) []byte {
	return fmt.Appendf(nil, "#!/bin/sh\n# A fake pullgate (%s).\necho '%s' >>\"$FAKE_LOGS/pullgate-runs\"\nenv >>\"$FAKE_LOGS/pullgate-env\"\n"+
		"echo \"%s ${0%%/*}\" >>\"$FAKE_LOGS/pullgate-dirs\"\n"+
		"if [ \"$1\" = version ]; then\n\tprintf '%%s\\n' '%s'\nfi\n",
		note, note, note, strings.Join(lines, "' '"))
}

// failingPullgate is a fake pullgate that does not run.
var failingPullgate = []byte("#!/bin/sh\necho 'cannot run' >&2\nexit 1\n")

// says returns the fake pullgate of each CPU of a release, for
// installer.release.
func says(lines ...string) func(arch string) []byte {
	return func(arch string) []byte { return fakePullgate(arch, lines...) }
}

// tarFile is a file in a tarball of tarGz.
type tarFile struct {
	name string
	mode int64
	data []byte
}

// tarGz returns a tar.gz file with these files.
func tarGz(t *testing.T, files ...tarFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		hdr := &tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), ModTime: time.Unix(1_760_000_000, 0)}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// installer runs install.sh against fakes.
type installer struct {
	t      *testing.T
	dir    string   // the working directory of the script
	script string   // the path of the script
	web    string   // the files of the fake GitHub
	bin    string   // the directory of --bin-dir
	tmp    string   // TMPDIR of the script: it must be empty after each run
	logs   string   // what the fake programs write down
	fakes  string   // the fake curl and uname, first in PATH
	gh     string   // the fake gh, for --gh
	hostGh string   // the gh of the host in the copy of the script; missing at first
	keep   string   // gh_keep_dir in the copy of the script; missing at first
	binArg string   // the value of --bin-dir, if it is not bin
	env    []string // more environment for the script
}

func newInstaller(t *testing.T) *installer {
	t.Helper()
	if os.Geteuid() == 0 {
		skipOrFail(t, "as root, install.sh runs only the programs of the system, not the fakes of the test")
	}
	for _, name := range []string{"sed", "tar", "gzip", "sha256sum", "install", "mktemp", "id", "stat", "cp", "env", "wc", "head", "sleep", "timeout", "sync"} {
		if _, err := exec.LookPath(name); err != nil {
			skipOrFail(t, "%s is not installed", name)
		}
	}
	// The script refuses a directory that group or others can write to.
	// Under a umask such as 002, t.TempDir is one.
	dir := privateDir(t)
	// The tests run a copy of the script whose gh of the host is in the
	// test directory, so the gh of the machine that runs the tests never
	// counts. It is missing until a test makes it.
	hostGh := filepath.Join(dir, "host", "gh")
	script := filepath.Join(dir, "install.sh")
	keep := filepath.Join(dir, "lib", "pullgate", "gh")
	writeFile(t, script, hostGhScript(t, hostGh, keep), 0o600)
	in := &installer{
		t:      t,
		dir:    dir,
		hostGh: hostGh,
		keep:   keep,
		script: script,
		web:    filepath.Join(dir, "web"),
		bin:    filepath.Join(dir, "bin"),
		tmp:    filepath.Join(dir, "tmp"),
		logs:   filepath.Join(dir, "logs"),
		fakes:  filepath.Join(dir, "fakes"),
		gh:     filepath.Join(dir, "gh"),
	}
	for _, d := range []string{in.web, in.bin, in.tmp, in.logs, in.fakes, filepath.Dir(hostGh), filepath.Join(dir, "lib")} {
		mkdir(t, d, 0o700)
	}
	writeFile(t, filepath.Join(in.fakes, "curl"), []byte(fakeCurl), 0o700)
	writeFile(t, filepath.Join(in.fakes, "uname"), []byte(fakeUname), 0o700)
	writeFile(t, in.gh, []byte(fakeGh), 0o700)
	if exec.CommandContext(t.Context(), filepath.Join(in.fakes, "uname"), "-s").Run() != nil {
		skipOrFail(t, "a program in the temporary directory %s cannot run", dir)
	}
	return in
}

// hostGhScript returns install.sh with the gh of the host at path, and
// the kept gh in the folder keep.
func hostGhScript(t *testing.T, path, keep string) []byte {
	t.Helper()
	script := readFile(t, "install.sh")
	keepLine := regexp.MustCompile(`(?m)^gh_keep_dir=/usr/local/lib/pullgate/gh$`)
	if n := len(keepLine.FindAll(script, -1)); n != 1 {
		t.Fatalf("install.sh has %d lines gh_keep_dir=/usr/local/lib/pullgate/gh, want 1", n)
	}
	script = keepLine.ReplaceAll(script, []byte("gh_keep_dir="+keep))
	line := regexp.MustCompile(`(?m)^host_gh=/usr/bin/gh$`)
	if n := len(line.FindAll(script, -1)); n != 1 {
		t.Fatalf("install.sh has %d lines host_gh=/usr/bin/gh, want 1", n)
	}
	return line.ReplaceAll(script, []byte("host_gh="+path))
}

// privateDir returns a new temporary directory with mode 0700, by its path
// without links: the script prints such paths.
func privateDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// mkdir makes the directory path with exactly mode.
func mkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// releaseJSON is the answer of the fake GitHub API for a release, in the
// form of the real one.
func releaseJSON(tag string) []byte {
	return fmt.Appendf(nil, "{\n  \"url\": \"https://api.github.com/repos/code6x/pullgate/releases/1\",\n"+
		"  \"tag_name\": %q,\n  \"name\": %q,\n  \"draft\": false\n}\n", tag, tag)
}

// latest makes tag the newest release on the fake GitHub API.
func (in *installer) latest(tag string) {
	in.serve(latestPath, releaseJSON(tag))
}

// release puts a release on the fake GitHub: its answer of the API, for
// each CPU a tarball with pullgate, LICENSE, README.md and CHANGELOG.md, and SHA256SUMS
// and the bundle. pullgate returns the file pullgate of each CPU.
func (in *installer) release(version string, pullgate func(arch string) []byte) {
	in.releaseWith(version, pullgate, &tarFile{"CHANGELOG.md", 0o644, []byte(madeUpChangelog)})
}

// madeUpChangelog is the CHANGELOG.md of the made-up releases.
const madeUpChangelog = "# Changelog\n\n## [0.2.0](https://example.com) (2026-11-01)\n\n### Features\n\n* a made-up feature\n"

// releaseWith is release, with changelog as CHANGELOG.md (nil: none).
func (in *installer) releaseWith(version string, pullgate func(arch string) []byte, changelog *tarFile) {
	in.serve(tagPath+version, releaseJSON("v"+version))
	var sums strings.Builder
	for _, arch := range []string{"amd64", "arm64"} {
		name := "pullgate_" + version + "_linux_" + arch + ".tar.gz"
		files := []tarFile{{"pullgate", 0o755, pullgate(arch)},
			{"LICENSE", 0o644, []byte("a made-up license\n")},
			{"README.md", 0o644, []byte("# a made-up readme\n")}}
		if changelog != nil {
			files = append(files, *changelog)
		}
		data := tarGz(in.t, files...)
		in.serve(releasePath+version+"/"+name, data)
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(data), name)
	}
	in.serve(releasePath+version+"/SHA256SUMS", []byte(sums.String()))
	in.serve(releasePath+version+"/pullgate_"+version+".sigstore.json", []byte(bundle(version)))
}

// bundle is the made-up bundle of a release.
func bundle(version string) string {
	return `{"mediaType": "application/vnd.dev.sigstore.bundle.v0.3+json", "release": "` + version + `"}` + "\n"
}

// ghRelease puts a tarball of gh 2.102.0 for amd64 on the fake GitHub,
// with the fake gh in it. It returns the SHA-256 of the tarball, in hex.
func (in *installer) ghRelease() string {
	data := tarGz(in.t,
		tarFile{"gh_2.102.0_linux_amd64/LICENSE", 0o644, []byte("a made-up license\n")},
		tarFile{"gh_2.102.0_linux_amd64/bin/gh", 0o755, []byte(fakeGh)})
	in.serve(ghPath+"2.102.0/gh_2.102.0_linux_amd64.tar.gz", data)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// serve puts a file at https://path on the fake GitHub.
func (in *installer) serve(path string, data []byte) {
	in.t.Helper()
	file := filepath.Join(in.web, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		in.t.Fatal(err)
	}
	writeFile(in.t, file, data, 0o600)
}

// unserve removes the file at https://path from the fake GitHub.
func (in *installer) unserve(path string) {
	in.t.Helper()
	if err := os.Remove(filepath.Join(in.web, filepath.FromSlash(path))); err != nil {
		in.t.Fatal(err)
	}
}

// installed makes data the installed pullgate.
func (in *installer) installed(data []byte) {
	writeFile(in.t, filepath.Join(in.bin, "pullgate"), data, 0o755)
}

// result is the end of a run of the script.
type result struct {
	code           int
	stdout, stderr string
}

// run runs the script with the arguments.
func (in *installer) run(args ...string) result {
	in.t.Helper()
	return runCmd(in.t, in.command(args...))
}

// runCmd runs cmd, and returns its exit code and output.
func runCmd(t *testing.T, cmd *exec.Cmd) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("cannot run %s: %v", cmd.Path, err)
	}
	return result{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

// command returns the command that runs the script with --bin-dir of the
// test and then args, with stdin from /dev/null. A --bin-dir in args
// comes later, so it counts.
func (in *installer) command(args ...string) *exec.Cmd {
	bin := in.bin
	if in.binArg != "" {
		bin = in.binArg
	}
	cmd := exec.CommandContext(in.t.Context(), "/bin/sh", append([]string{in.script, "--bin-dir", bin}, args...)...)
	cmd.Dir = in.dir
	cmd.Env = append([]string{
		"PATH=" + in.fakes + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + in.dir,
		"TMPDIR=" + in.tmp,
		"FAKE_WEB=" + in.web,
		"FAKE_LOGS=" + in.logs,
	}, in.env...)
	return cmd
}

// files returns the mode and the content of each file in dir, by name: a
// link has its target, and a directory or another kind of file has only
// its mode.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, e.Name())
		got[e.Name()] = info.Mode().String()
		switch {
		case info.Mode().IsRegular():
			got[e.Name()] += " " + string(readFile(t, path))
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				t.Fatal(err)
			}
			got[e.Name()] += " -> " + target
		}
	}
	return got
}

// checkTmpGone checks that the temporary directory of the script is gone.
func (in *installer) checkTmpGone() {
	in.t.Helper()
	if left := files(in.t, in.tmp); len(left) != 0 {
		in.t.Errorf("the temporary directory is still there: %v", slices.Sorted(maps.Keys(left)))
	}
}

// checkFailed checks a run that must fail with code and a last line that
// holds want, and that it changed nothing in the bin directory.
func (in *installer) checkFailed(r result, code int, want string, before map[string]string) {
	in.t.Helper()
	end := " (exit " + strconv.Itoa(code) + ")\n"
	if code == 1 {
		end = "; nothing was installed" + end
	}
	last := lastLine(r.stderr)
	if r.code != code || !strings.HasPrefix(last, "pullgate: ") || !strings.Contains(last, want) || !strings.HasSuffix(last, end) {
		in.t.Errorf("exit code %d, last line %q; want %d and a line with %q and %q\nstdout:\n%s\nstderr:\n%s",
			r.code, last, code, want, end, r.stdout, r.stderr)
	}
	if after := files(in.t, in.bin); !maps.Equal(after, before) {
		in.t.Errorf("the bin directory changed: %v, before %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
	}
	in.checkTmpGone()
}

// curlCalls returns the arguments of each call of curl.
func (in *installer) curlCalls() [][]string {
	in.t.Helper()
	var calls [][]string
	for _, line := range in.log("curl") {
		calls = append(calls, strings.Fields(line))
	}
	return calls
}

// urls returns the URL of each call of curl, in order.
func (in *installer) urls() []string {
	in.t.Helper()
	var urls []string
	for _, call := range in.curlCalls() {
		urls = append(urls, call[len(call)-1])
	}
	return urls
}

// log returns the lines that a fake wrote to the log name, or none.
func (in *installer) log(name string) []string {
	in.t.Helper()
	data, err := os.ReadFile(filepath.Join(in.logs, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		in.t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// ghChecked reports whether gh attestation verify ran.
func (in *installer) ghChecked() bool {
	return in.log("gh-args") != nil
}

// releaseURLs are the URLs of the files of a release, for amd64.
func releaseURLs(version string) []string {
	base := "https://" + releasePath + version + "/"
	return []string{base + "pullgate_" + version + "_linux_amd64.tar.gz", base + "SHA256SUMS", base + "pullgate_" + version + ".sigstore.json"}
}

const latestURL = "https://" + latestPath

// tagURL is the URL of the API for the release of version.
func tagURL(version string) string { return "https://" + tagPath + version }

// TestInstall installs a release where no pullgate is, when every check
// passes, and checks how the script ran curl, gh and the new pullgate.
func TestInstall(t *testing.T) {
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	// Tokens, a host and other places for the config of gh: none of them
	// may reach gh or the new pullgate. The token has the form of a GitHub
	// token, so GITHUB_TOKEN goes to the API call (TestInstallGitHubToken).
	token := "made_up_token_" + rand.Text()
	for _, name := range tokenVars {
		in.env = append(in.env, name+"="+token)
	}
	// The variable of the script for the token: one from the environment
	// must not make the token an exported variable.
	in.env = append(in.env, "api_token=made-up")
	in.env = append(in.env, "GH_CONFIG_DIR=/nonexistent/gh", "XDG_CONFIG_HOME=/nonexistent/config",
		"XDG_CACHE_HOME=/nonexistent/cache", "XDG_DATA_HOME=/nonexistent/data", "XDG_STATE_HOME=/nonexistent/state")
	// Variables that change what the programs do: the script removes
	// them. Through TAR_OPTIONS, tar would run a command.
	ran := filepath.Join(in.dir, "tar-ran-a-command")
	in.env = append(in.env, "TAR_OPTIONS=--checkpoint=1 --checkpoint-action=exec=touch "+ran, "LC_ALL=de_DE.UTF-8")
	for _, name := range unsafeVars {
		in.env = append(in.env, name+"=/nonexistent/made-up")
	}

	r := in.run("--gh", in.gh)
	if r.code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	// Only pullgate of amd64 is in the bin directory, with mode 0755.
	want := map[string]string{"pullgate": "-rwxr-xr-x " + string(fakePullgate("amd64", "pullgate 0.2.0"))}
	if got := files(t, in.bin); !maps.Equal(got, want) {
		t.Errorf("the bin directory holds %q, want %q", got, want)
	}
	in.checkTmpGone()
	for _, s := range []string{"Installing pullgate 0.2.0 as " + in.bin + "/pullgate.", "version says: pullgate 0.2.0",
		"This script restarts nothing.", "systemctl restart pullgate-listen.service", "pullgate-run@NAME.timer",
		"pullgate-apply@NAME.path", "pullgate-check@NAME.path"} {
		if !strings.Contains(r.stdout, s) {
			t.Errorf("stdout does not say %q:\n%s", s, r.stdout)
		}
	}
	if _, err := os.Lstat(ran); err == nil {
		t.Error("tar ran the command of TAR_OPTIONS")
	}

	// curl: the newest release, then the files of the release, each with
	// no .curlrc, over HTTPS only, with TLS 1.2 or newer, failing on an
	// HTTP error, with retries, a time limit and a size limit.
	wantURLs := append([]string{latestURL}, releaseURLs("0.2.0")...)
	if got := in.urls(); !slices.Equal(got, wantURLs) {
		t.Errorf("curl got the URLs\n%q\nwant\n%q", got, wantURLs)
	}
	for i, call := range in.curlCalls() {
		if call[0] != "-q" {
			t.Errorf("a call of curl does not start with -q, so curl reads .curlrc: %q", call)
		}
		limit := maxSmall
		if strings.HasSuffix(call[len(call)-1], ".tar.gz") {
			limit = maxBig
		}
		for _, want := range [][]string{{"--proto", "=https"}, {"--proto-redir", "=https"}, {"--tlsv1.2"}, {"--fail"},
			{"--retry", "3"}, {"--max-time", "600"}, {"--max-filesize", limit}} {
			if !slices.ContainsFunc(windows(call, len(want)), func(w []string) bool { return slices.Equal(w, want) }) {
				t.Errorf("call %d of curl has no %q: %q", i, want, call)
			}
		}
	}

	// gh: its version, then the check with the identity of
	// docs/releasing.md, of the file that the script downloaded.
	if got, want := in.log("gh"), []string{"--version", "attestation verify"}; len(got) != 2 || got[0] != want[0] || !strings.HasPrefix(got[1], want[1]) {
		t.Fatalf("calls of gh: %q, want --version and then attestation verify", got)
	}
	args := in.log("gh-args")
	if len(args) < 3 {
		t.Fatalf("gh got %q", args)
	}
	tmp := filepath.Dir(args[2]) // the temporary directory of the script
	if filepath.Dir(tmp) != in.tmp || !strings.HasPrefix(filepath.Base(tmp), "pullgate-install.") {
		t.Errorf("gh checked %s, not a file in a new directory in TMPDIR %s", args[2], in.tmp)
	}
	wantArgs := []string{"attestation", "verify", filepath.Join(tmp, "pullgate_0.2.0_linux_amd64.tar.gz"),
		"--bundle", filepath.Join(tmp, "pullgate_0.2.0.sigstore.json"),
		"--repo", "code6x/pullgate", "--cert-identity", certIdentity, "--deny-self-hosted-runners"}
	if !slices.Equal(args, wantArgs) {
		t.Errorf("gh got the arguments\n%q\nwant\n%q", args, wantArgs)
	}
	served := readFile(t, filepath.Join(in.web, releasePath+"0.2.0", "pullgate_0.2.0_linux_amd64.tar.gz"))
	if checked := readFile(t, filepath.Join(in.logs, "gh-file")); !bytes.Equal(checked, served) {
		t.Error("gh checked another file than the tarball of the release")
	}
	if checked := readFile(t, filepath.Join(in.logs, "gh-bundle")); string(checked) != bundle("0.2.0") {
		t.Errorf("gh checked with the bundle %q, want %q", checked, bundle("0.2.0"))
	}

	// Only the call of the API got GITHUB_TOKEN, and only through the
	// config on stdin.
	wantAuth := []string{latestURL + " Bearer " + token}
	for _, u := range releaseURLs("0.2.0") {
		wantAuth = append(wantAuth, u+" none")
	}
	if got := in.log("curl-auth"); !slices.Equal(got, wantAuth) {
		t.Errorf("curl got the headers\n%q\nwant\n%q", got, wantAuth)
	}
	// The new pullgate got no token and no host for gh.
	pgEnv := strings.Join(in.log("pullgate-env"), "\n")
	if strings.Contains(pgEnv, token) {
		t.Error("the new pullgate got the token")
	}
	for _, name := range tokenVars {
		if strings.Contains("\n"+pgEnv, "\n"+name+"=") {
			t.Errorf("the new pullgate got %s", name)
		}
	}

	// The new pullgate ran first from the temporary directory, then as the
	// new file in the bin directory before the rename, and then as the
	// installed file.
	wantDirs := []string{"amd64 " + filepath.Join(tmp, "new"), "amd64 " + in.bin, "amd64 " + in.bin}
	if got := in.log("pullgate-dirs"); !slices.Equal(got, wantDirs) {
		t.Errorf("the new pullgate ran in\n%q\nwant\n%q", got, wantDirs)
	}

	// The environment of gh, for both calls: no token and no host, its
	// home, config and XDG directories in the temporary directory, no
	// update notices, prompts or telemetry, LC_ALL=C, and none of the
	// unsafe variables.
	for _, call := range []string{"--version", "attestation"} {
		env := readEnv(t, filepath.Join(in.logs, "gh-env-"+call))
		for _, name := range append(slices.Clone(tokenVars), append([]string{"TAR_OPTIONS"}, unsafeVars...)...) {
			if v, ok := env[name]; ok {
				t.Errorf("gh %s got %s (%d bytes)", call, name, len(v))
			}
		}
		for name, value := range env {
			if strings.Contains(value, token) {
				t.Errorf("gh %s got the token in %s", call, name)
			}
		}
		if env["HOME"] != filepath.Join(tmp, "home") {
			t.Errorf("gh %s got HOME=%q, want %q", call, env["HOME"], filepath.Join(tmp, "home"))
		}
		for _, name := range []string{"GH_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
			if !strings.HasPrefix(env[name], tmp+"/") {
				t.Errorf("gh %s got %s=%q, want a directory in %s", call, name, env[name], tmp)
			}
		}
		for name, want := range map[string]string{"GH_NO_UPDATE_NOTIFIER": "1", "GH_NO_EXTENSION_UPDATE_NOTIFIER": "1",
			"GH_PROMPT_DISABLED": "1", "GH_TELEMETRY": "false", "LC_ALL": "C"} {
			if env[name] != want {
				t.Errorf("gh %s got %s=%q, want %q", call, name, env[name], want)
			}
		}
	}
}

// TestInstallReplaces replaces an installed pullgate: an older version,
// one whose version is not known with --reinstall, the same one with
// --reinstall, and with --version an older one (a downgrade). It also
// installs with paths that the script takes as safe.
func TestInstallReplaces(t *testing.T) {
	all := append([]string{latestURL}, releaseURLs("0.2.0")...)
	for _, tt := range []struct {
		name      string
		installed []byte              // the pullgate that is installed before
		setup     func(in *installer) // more changes before the run
		args      []string            // after --gh
		arch      string              // the CPU of the tarball that must be installed
		say       string              // a part of stdout
		urls      []string            // what curl gets
	}{
		{name: "an older version", installed: fakePullgate("installed", "pullgate 0.1.0"), arch: "amd64",
			say: "Updating BIN/pullgate from pullgate 0.1.0 to pullgate 0.2.0.", urls: all},
		{name: "a build from the source, with --reinstall", installed: fakePullgate("installed", "pullgate dev"),
			args: []string{"--reinstall"}, arch: "amd64",
			say: "BIN/pullgate has an unknown version. pullgate 0.2.0 will replace it, as --reinstall asks.", urls: all},
		{name: "a file that prints nothing, with --reinstall", installed: []byte("#!/bin/sh\n"),
			args: []string{"--reinstall"}, arch: "amd64", say: "has an unknown version", urls: all},
		{name: "a file that does not run, with --reinstall", installed: failingPullgate,
			args: []string{"--reinstall"}, arch: "amd64", say: "has an unknown version", urls: all},
		{name: "the same version, with --reinstall", installed: fakePullgate("installed", "pullgate 0.2.0"),
			args: []string{"--reinstall"}, arch: "amd64",
			say: "Installing pullgate 0.2.0 again as BIN/pullgate, as --reinstall asks.", urls: all},
		{name: "a downgrade, with --version", installed: fakePullgate("installed", "pullgate 0.3.0"),
			args: []string{"--version", "0.2.0"}, arch: "amd64",
			say:  "This is a downgrade: replacing pullgate 0.3.0 with the older pullgate 0.2.0, as --version asks.",
			urls: append([]string{tagURL("0.2.0")}, releaseURLs("0.2.0")...)},
		{name: "on arm64", setup: env("FAKE_UNAME_M=aarch64"), arch: "arm64", say: "Installing pullgate 0.2.0",
			urls: []string{latestURL, "https://" + releasePath + "0.2.0/pullgate_0.2.0_linux_arm64.tar.gz",
				"https://" + releasePath + "0.2.0/SHA256SUMS", "https://" + releasePath + "0.2.0/pullgate_0.2.0.sigstore.json"}},
		{name: "on amd64, when uname -m says amd64", setup: env("FAKE_UNAME_M=amd64"), arch: "amd64",
			say: "Installing pullgate 0.2.0", urls: all},
		{name: "with gh 2.93.0, the oldest that counts", setup: env("FAKE_GH_VERSION=2.93.0"), arch: "amd64",
			say: "with gh 2.93.0.", urls: all},
		// A directory with the sticky bit, as /tmp, may let others write.
		{name: "a TMPDIR with the sticky bit", setup: func(in *installer) {
			in.tmp = filepath.Join(in.dir, "shared-tmp")
			mkdir(in.t, in.tmp, 0o777|os.ModeSticky)
		}, arch: "amd64", say: "Installing pullgate 0.2.0", urls: all},
		{name: "a bin directory in a directory with the sticky bit", setup: func(in *installer) {
			mkdir(in.t, filepath.Join(in.dir, "shared"), 0o777|os.ModeSticky)
			in.bin = filepath.Join(in.dir, "shared", "bin")
			mkdir(in.t, in.bin, 0o755)
		}, arch: "amd64", say: "Installing pullgate 0.2.0", urls: all},
		// A link in the path of the bin directory is followed once, and the
		// script uses the real path from then on.
		{name: "a bin directory behind a link", setup: func(in *installer) {
			in.binArg = filepath.Join(in.dir, "bin-link")
			if err := os.Symlink(in.bin, in.binArg); err != nil {
				in.t.Fatal(err)
			}
		}, arch: "amd64", say: "Installing pullgate 0.2.0 as BIN/pullgate.", urls: all},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			if tt.installed != nil {
				in.installed(tt.installed)
			}
			if tt.setup != nil {
				tt.setup(in)
			}
			r := in.run(append([]string{"--gh", in.gh}, tt.args...)...)
			if r.code != 0 {
				t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			want := map[string]string{"pullgate": "-rwxr-xr-x " + string(fakePullgate(tt.arch, "pullgate 0.2.0"))}
			if got := files(t, in.bin); !maps.Equal(got, want) {
				t.Errorf("the bin directory holds %q, want %q", got, want)
			}
			if say := strings.ReplaceAll(tt.say, "BIN", in.bin); !strings.Contains(r.stdout, say) {
				t.Errorf("stdout does not say %q:\n%s", say, r.stdout)
			}
			if got := in.urls(); !slices.Equal(got, tt.urls) {
				t.Errorf("curl got the URLs\n%q\nwant\n%q", got, tt.urls)
			}
			in.checkTmpGone()
		})
	}
}

// TestInstallNothingToDo: the version is installed already, or the
// installed one is newer and --version does not ask for the older one.
// The script exits with 0, downloads no file of the release and changes
// nothing. It says that it did not check the installed file.
func TestInstallNothingToDo(t *testing.T) {
	for _, tt := range []struct {
		name      string
		installed string
		args      []string
		say       string
		urls      []string
	}{
		{"same version, the newest release", "0.2.0", nil, "BIN/pullgate says that it is pullgate 0.2.0 already. Nothing to do.\n" +
			"This did not check the installed file. To replace it with a checked copy, run this again with --reinstall.",
			[]string{latestURL}},
		{"same version, with --version", "0.2.0", []string{"--version", "0.2.0"}, "says that it is pullgate 0.2.0 already",
			[]string{tagURL("0.2.0")}},
		{"a newer version", "0.3.0", nil,
			"BIN/pullgate says that it is pullgate 0.3.0, which is newer than 0.2.0, the newest release. Nothing to do.\n" +
				"This did not check the installed file. To install 0.2.0 anyway, run this again with --version 0.2.0.",
			[]string{latestURL}},
		{"a newer version in the second number", "0.10.0", nil, "which is newer than 0.2.0", []string{latestURL}},
		{"a newer version in the first number", "1.0.0", nil, "which is newer than 0.2.0", []string{latestURL}},
		{"a newer version, with --reinstall", "0.3.0", []string{"--reinstall"}, "which is newer than 0.2.0", []string{latestURL}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.installed(fakePullgate("installed", "pullgate "+tt.installed))
			before := files(t, in.bin)
			r := in.run(append([]string{"--gh", in.gh}, tt.args...)...)
			if r.code != 0 || r.stderr != "" {
				t.Errorf("exit code %d, stderr %q; want 0 and nothing", r.code, r.stderr)
			}
			if say := strings.ReplaceAll(tt.say, "BIN", in.bin); !strings.Contains(r.stdout, say) {
				t.Errorf("stdout does not say %q:\n%s", say, r.stdout)
			}
			if got := in.urls(); !slices.Equal(got, tt.urls) {
				t.Errorf("curl got the URLs %q, want %q", got, tt.urls)
			}
			if in.ghChecked() {
				t.Error("gh checked an attestation")
			}
			if after := files(t, in.bin); !maps.Equal(after, before) {
				t.Errorf("the bin directory changed")
			}
			in.checkTmpGone()
		})
	}
}

// TestInstallDenies: each failed check stops the script with exit code 1
// and a last line that says why and that nothing was installed. The old
// pullgate stays, and no new file is left next to it.
func TestInstallDenies(t *testing.T) {
	const tarball = "pullgate_0.2.0_linux_amd64.tar.gz"
	sums := func(lines ...string) func(in *installer) {
		return func(in *installer) {
			in.serve(releasePath+"0.2.0/SHA256SUMS", []byte(strings.Join(lines, "")))
		}
	}
	sumOf := func(in *installer, arch string) string {
		data := readFile(in.t, filepath.Join(in.web, releasePath+"0.2.0", "pullgate_0.2.0_linux_"+arch+".tar.gz"))
		return fmt.Sprintf("%x", sha256.Sum256(data))
	}
	for _, tt := range []struct {
		name      string
		installed []byte              // the installed pullgate; nil: pullgate 0.1.0
		setup     func(in *installer) // after the newest release 0.2.0 is on the fake GitHub
		args      []string            // nil: --gh with the fake gh
		want      string              // a part of the last line
		checked   bool                // whether gh attestation verify ran
		noCurl    bool                // whether the script must stop before any download
		noRun     bool                // whether the script must run no pullgate and no gh
	}{
		// The platform.
		{name: "platform not supported", setup: env("FAKE_UNAME_S=Darwin"), noCurl: true,
			want: "pullgate runs on Linux only, and this is Darwin"},
		{name: "cpu not supported", setup: env("FAKE_UNAME_M=riscv64"), noCurl: true,
			want: "amd64 and arm64 only, and this machine is riscv64"},
		{name: "cpu armv7 not supported", setup: env("FAKE_UNAME_M=armv7l"), noCurl: true,
			want: "amd64 and arm64 only, and this machine is armv7l"},

		// The paths that the script runs programs from and writes to.
		{name: "no bin directory", args: []string{"--bin-dir", "/nonexistent/bin"}, noCurl: true, noRun: true,
			want: "/nonexistent/bin is not a directory"},
		{name: "bin directory not writable", setup: func(in *installer) { chmod(in.t, in.bin, 0o500) },
			noCurl: true, noRun: true, want: "cannot write to BIN; run this as root"},
		{name: "bin directory writable by others", setup: func(in *installer) { chmod(in.t, in.bin, 0o777) },
			noCurl: true, noRun: true, want: "group or others can write to BIN; only root or user"},
		{name: "bin directory writable by group", setup: func(in *installer) { chmod(in.t, in.bin, 0o770) },
			noCurl: true, noRun: true, want: "group or others can write to BIN;"},
		{name: "bin directory with the sticky bit", setup: func(in *installer) { chmod(in.t, in.bin, 0o777|os.ModeSticky) },
			noCurl: true, noRun: true, want: "group or others can write to BIN;"},
		{name: "bin directory in a directory writable by others", setup: func(in *installer) {
			open := filepath.Join(in.dir, "open")
			mkdir(in.t, open, 0o777)
			in.bin = filepath.Join(open, "bin")
			mkdir(in.t, in.bin, 0o700)
			in.installed(fakePullgate("installed", "pullgate 0.1.0"))
		}, noCurl: true, noRun: true, want: "group or others can write to DIR/open;"},
		{name: "target writable by others", setup: func(in *installer) { chmod(in.t, filepath.Join(in.bin, "pullgate"), 0o777) },
			noCurl: true, noRun: true, want: "group or others can write to BIN/pullgate;"},
		{name: "target is a symlink", setup: func(in *installer) {
			mkdir(in.t, filepath.Join(in.dir, "elsewhere"), 0o700)
			writeFile(in.t, filepath.Join(in.dir, "elsewhere", "pullgate"), fakePullgate("elsewhere", "pullgate 0.1.0"), 0o755)
			replace(in.t, filepath.Join(in.bin, "pullgate"), func(path string) error {
				return os.Symlink(filepath.Join(in.dir, "elsewhere", "pullgate"), path)
			})
		}, noCurl: true, noRun: true, want: "BIN/pullgate is a link; the script replaces only a file"},
		{name: "target is a directory", setup: func(in *installer) {
			replace(in.t, filepath.Join(in.bin, "pullgate"), func(path string) error { return os.Mkdir(path, 0o700) })
		}, noCurl: true, noRun: true, want: "BIN/pullgate is not a file"},
		{name: "target is a pipe", setup: func(in *installer) {
			replace(in.t, filepath.Join(in.bin, "pullgate"), func(path string) error { return syscall.Mkfifo(path, 0o600) })
		}, noCurl: true, noRun: true, want: "BIN/pullgate is not a file"},
		{name: "TMPDIR writable by others", setup: func(in *installer) {
			in.tmp = filepath.Join(in.dir, "open-tmp")
			mkdir(in.t, in.tmp, 0o777)
		}, noCurl: true, noRun: true, want: "group or others can write to DIR/open-tmp;"},
		{name: "TMPDIR in a directory writable by others", setup: func(in *installer) {
			mkdir(in.t, filepath.Join(in.dir, "open"), 0o777)
			in.tmp = filepath.Join(in.dir, "open", "tmp")
			mkdir(in.t, in.tmp, 0o700)
		}, noCurl: true, noRun: true, want: "group or others can write to DIR/open;"},
		{name: "no TMPDIR", setup: env("TMPDIR=/nonexistent/tmp"), noCurl: true, noRun: true,
			want: "cannot find the directory /nonexistent/tmp"},
		{name: "gh writable by others", setup: func(in *installer) { chmod(in.t, in.gh, 0o777) },
			noCurl: true, noRun: true, want: "group or others can write to DIR/gh;"},
		{name: "gh in a directory writable by others", setup: func(in *installer) {
			mkdir(in.t, filepath.Join(in.dir, "open"), 0o777)
			in.gh = filepath.Join(in.dir, "open", "gh")
			writeFile(in.t, in.gh, []byte(fakeGh), 0o700)
		}, noCurl: true, noRun: true, want: "group or others can write to DIR/open;"},
		{name: "gh is a symlink", setup: func(in *installer) {
			link := filepath.Join(in.dir, "gh-link")
			if err := os.Symlink(in.gh, link); err != nil {
				in.t.Fatal(err)
			}
			in.gh = link
		}, noCurl: true, noRun: true, want: "--gh DIR/gh-link is not a program file; name the file itself, not a link"},
		{name: "gh missing", args: []string{"--gh", "/nonexistent/gh"}, noCurl: true, noRun: true,
			want: "--gh /nonexistent/gh is not a program file"},
		{name: "gh not a program", setup: func(in *installer) { chmod(in.t, in.gh, 0o600) },
			noCurl: true, noRun: true, want: "--gh DIR/gh is not a program file"},

		// The installed version.
		{name: "installed version unknown", installed: fakePullgate("installed", "pullgate dev"),
			want: "BIN/pullgate has an unknown version (a build from the source, or it does not run); " +
				"to replace it with pullgate 0.2.0, run this again with --reinstall"},
		{name: "installed version prints nothing", installed: []byte("#!/bin/sh\n"), want: "has an unknown version"},
		{name: "installed file does not run", installed: failingPullgate, want: "has an unknown version"},

		// The release and its files.
		{name: "no answer from the API", setup: func(in *installer) { in.unserve(latestPath) },
			want: "cannot ask GitHub for the newest release"},
		{name: "API answer too big", setup: func(in *installer) {
			in.serve(latestPath, bytes.Repeat([]byte(" "), 1<<20+1))
		}, want: "cannot ask GitHub for the newest release"},
		{name: "no release for --version", args: []string{"--version", "0.9.0"},
			want: "cannot get the release v0.9.0 from GitHub"},
		{name: "release tag does not match --version", setup: func(in *installer) {
			in.serve(tagPath+"0.2.0", releaseJSON("v0.2.1"))
		}, args: []string{"--version", "0.2.0"}, want: "GitHub names the release v0.2.0 as v0.2.1"},
		{name: "tag without v", setup: latest("0.2.0"), want: "GitHub does not name the release in the form vX.Y.Z"},
		{name: "tag with two numbers", setup: latest("v0.2"), want: "in the form vX.Y.Z"},
		{name: "tag with four numbers", setup: latest("v0.2.0.1"), want: "in the form vX.Y.Z"},
		{name: "tag with a leading zero", setup: latest("v0.02.0"), want: "in the form vX.Y.Z"},
		{name: "tag of a pre-release", setup: latest("v0.2.0-rc.1"), want: "in the form vX.Y.Z"},
		{name: "tag with a long number", setup: latest("v0.2.1234567890"), want: "in the form vX.Y.Z"},
		{name: "tag with a space", setup: latest("v0.2.0 "), want: "in the form vX.Y.Z"},
		{name: "two tags", setup: func(in *installer) {
			in.serve(latestPath, []byte("{\n  \"tag_name\": \"v0.2.0\",\n  \"tag_name\": \"v0.3.0\"\n}\n"))
		}, want: "in the form vX.Y.Z"},
		{name: "no tag", setup: func(in *installer) {
			in.serve(latestPath, []byte("{\n  \"name\": \"v0.2.0\"\n}\n"))
		}, want: "in the form vX.Y.Z"},
		{name: "no tarball", setup: func(in *installer) { in.unserve(releasePath + "0.2.0/" + tarball) },
			want: "cannot download https://" + releasePath + "0.2.0/" + tarball},
		{name: "no SHA256SUMS", setup: func(in *installer) { in.unserve(releasePath + "0.2.0/SHA256SUMS") },
			want: "cannot download https://" + releasePath + "0.2.0/SHA256SUMS"},
		{name: "SHA256SUMS too big", setup: func(in *installer) {
			sums(sumOf(in, "amd64")+"  "+tarball+"\n", strings.Repeat("#", 1<<20))(in)
		}, want: "cannot download https://" + releasePath + "0.2.0/SHA256SUMS"},
		{name: "no bundle", setup: func(in *installer) { in.unserve(releasePath + "0.2.0/pullgate_0.2.0.sigstore.json") },
			want: "cannot download https://" + releasePath + "0.2.0/pullgate_0.2.0.sigstore.json"},
		{name: "wrong sha256", setup: func(in *installer) {
			sums(sumOf(in, "arm64")+"  "+tarball+"\n", sumOf(in, "arm64")+"  pullgate_0.2.0_linux_arm64.tar.gz\n")(in)
		}, want: "the SHA-256 of " + tarball + " is not the one in SHA256SUMS"},
		{name: "SHA256SUMS has no line for the tarball", setup: func(in *installer) {
			sums(sumOf(in, "arm64") + "  pullgate_0.2.0_linux_arm64.tar.gz\n")(in)
		}, want: "SHA256SUMS of the release has no line for " + tarball},
		{name: "SHA256SUMS has a line for a longer name only", setup: func(in *installer) {
			sums(sumOf(in, "amd64") + "  " + tarball + ".old\n")(in)
		}, want: "SHA256SUMS of the release has no line for " + tarball},
		{name: "SHA256SUMS has two lines for the tarball", setup: func(in *installer) {
			sums(sumOf(in, "amd64")+"  "+tarball+"\n", sumOf(in, "amd64")+" *"+tarball+"\n")(in)
		}, want: "SHA256SUMS of the release has more than one line for " + tarball},

		// gh and the attestation.
		{name: "attestation fails", setup: env("FAKE_GH_EXIT=1"), checked: true,
			want: "gh attestation verify failed or ran longer than 300 seconds, so it is not proven that the release workflow built " + tarball + "; read the output of gh above"},
		{name: "gh too old", setup: env("FAKE_GH_VERSION=2.92.0"), want: " is gh 2.92.0; it must be gh 2.93.0 or newer"},
		{name: "gh pre-release", setup: env("FAKE_GH_VERSION=2.93.0-rc.1"), want: "cannot tell the version of "},
		{name: "gh version with more", setup: env("FAKE_GH_VERSION=2.102.0+ds1"), want: "cannot tell the version of "},
		{name: "gh with no version", setup: env("FAKE_GH_VERSION=DEV"), want: "cannot tell the version of "},
		{name: "gh --version fails", setup: env("FAKE_GH_VERSION_EXIT=1"), want: "/gh --version (check that "},
		{name: "downloaded gh with another sha256", setup: func(in *installer) { in.ghRelease() }, args: []string{},
			want: "the SHA-256 of gh_2.102.0_linux_amd64.tar.gz is not the one in this script"},
		{name: "no gh to download", args: []string{}, want: "cannot download gh_2.102.0_linux_amd64.tar.gz"},

		// The new pullgate. The attestation proves which workflow built a
		// file, not which version it is. A release 0.3.0 with an attested
		// build of 0.2.0 passes the checksum and the attestation, and must
		// still fail.
		{name: "binary reports another version", setup: rel(says("pullgate 0.1.0")), checked: true,
			want: "the new pullgate does not say that it is pullgate 0.2.0"},
		{name: "attested older build under a newer name", setup: func(in *installer) {
			in.latest("v0.3.0")
			in.release("0.3.0", says("pullgate 0.2.0"))
		}, checked: true, want: "the new pullgate does not say that it is pullgate 0.3.0"},
		{name: "binary prints more than its version", setup: rel(says("pullgate 0.2.0", "pullgate 0.3.0")), checked: true,
			want: "the new pullgate does not say that it is pullgate 0.2.0"},
		{name: "binary prints a v", setup: rel(says("pullgate v0.2.0")), checked: true,
			want: "the new pullgate does not say that it is pullgate 0.2.0"},
		{name: "binary does not run", setup: rel(func(string) []byte { return failingPullgate }), checked: true,
			want: "the new pullgate does not run, or runs longer than 60 seconds (if programs cannot run in "},
		{name: "tarball without pullgate", setup: func(in *installer) {
			data := tarGz(in.t, tarFile{"LICENSE", 0o644, []byte("a made-up license\n")})
			in.serve(releasePath+"0.2.0/"+tarball, data)
			sums(fmt.Sprintf("%x  %s\n", sha256.Sum256(data), tarball))(in)
		}, checked: true, want: "cannot take pullgate out of " + tarball},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			installed := tt.installed
			if installed == nil {
				installed = fakePullgate("installed", "pullgate 0.1.0")
			}
			in.installed(installed)
			if tt.setup != nil {
				tt.setup(in)
			}
			args := tt.args
			if args == nil {
				args = []string{"--gh", in.gh}
			} else if len(args) > 0 && args[0] == "--version" {
				args = append([]string{"--gh", in.gh}, args...)
			}
			before := files(t, in.bin)
			r := in.run(args...)
			want := strings.NewReplacer("BIN", in.bin, "DIR", in.dir).Replace(tt.want)
			in.checkFailed(r, 1, want, before)
			if in.ghChecked() != tt.checked {
				t.Errorf("gh attestation verify ran: %v, want %v", in.ghChecked(), tt.checked)
			}
			if urls := in.urls(); tt.noCurl && len(urls) != 0 {
				t.Errorf("curl got %q, want no call", urls)
			}
			if runs := append(in.log("pullgate-runs"), in.log("gh")...); tt.noRun && len(runs) != 0 {
				t.Errorf("the script ran a pullgate or a gh: %q", runs)
			}
			// The new pullgate runs only after the attestation passed.
			if ranNew := slices.ContainsFunc(in.log("pullgate-runs"), func(s string) bool { return s == "amd64" }); ranNew && !tt.checked {
				t.Error("the new pullgate ran, but the attestation was not checked")
			}
		})
	}
}

// TestInstallRunsNoNewFileBeforeTheCheck: when the attestation fails, the
// new pullgate never runs, not even for its version.
func TestInstallRunsNoNewFileBeforeTheCheck(t *testing.T) {
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.installed(fakePullgate("installed", "pullgate 0.1.0"))
	in.env = append(in.env, "FAKE_GH_EXIT=1")
	before := files(t, in.bin)
	r := in.run("--gh", in.gh)
	in.checkFailed(r, 1, "gh attestation verify failed", before)
	// Only the installed pullgate ran, for its version.
	if runs := in.log("pullgate-runs"); !slices.Equal(runs, []string{"installed"}) {
		t.Errorf("these copies of pullgate ran: %q, want only the installed one", runs)
	}
}

// env returns a setup that adds the variables to the environment of the
// script.
func env(vars ...string) func(in *installer) {
	return func(in *installer) { in.env = append(in.env, vars...) }
}

// latest returns a setup that makes tag the newest release.
func latest(tag string) func(in *installer) {
	return func(in *installer) { in.latest(tag) }
}

// rel returns a setup that makes the release 0.2.0 again, with these
// files pullgate.
func rel(pullgate func(arch string) []byte) func(in *installer) {
	return func(in *installer) { in.release("0.2.0", pullgate) }
}

// chmod sets the mode of path, and sets it back to 0700 at the end of the
// test, so that the temporary directory can be removed.
func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
}

// replace removes the file path and makes something else there with
// create.
func replace(t *testing.T, path string, create func(path string) error) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := create(path); err != nil {
		t.Fatal(err)
	}
}

// TestInstallUsage: wrong arguments stop the script with exit code 64,
// before it downloads anything.
func TestInstallUsage(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--bogus"}, "unknown argument: --bogus"},
		{[]string{"0.2.0"}, "unknown argument: 0.2.0"},
		{[]string{"--version=0.2.0"}, "unknown argument: --version=0.2.0"},
		{[]string{"--reinstall=yes"}, "unknown argument: --reinstall=yes"},
		{[]string{"--version"}, "--version needs a version, such as 0.2.0"},
		{[]string{"--version", "0.2"}, "--version must be X.Y.Z, such as 0.2.0"},
		{[]string{"--version", "v0.2.0"}, "--version must be X.Y.Z"},
		{[]string{"--version", "0.2.0.1"}, "--version must be X.Y.Z"},
		{[]string{"--version", "0.2.0-rc.1"}, "--version must be X.Y.Z"},
		{[]string{"--version", "00.2.0"}, "--version must be X.Y.Z"},
		{[]string{"--version", "0.-2.0"}, "--version must be X.Y.Z"},
		{[]string{"--version", ""}, "--version must be X.Y.Z"},
		{[]string{"--version", "--bin-dir"}, "--version must be X.Y.Z"},
		{[]string{"--bin-dir"}, "--bin-dir needs a directory"},
		{[]string{"--bin-dir", "bin"}, "--bin-dir must be an absolute path"},
		{[]string{"--gh"}, "--gh needs the path of gh"},
		{[]string{"--gh", "gh"}, "--gh must be an absolute path"},
		{[]string{"--sha256"}, "--sha256 needs the SHA-256"},
		{[]string{"--version", "0.2.0", "--sha256", strings.Repeat("A", 64)}, "--sha256 must be 64 hex digits in lower case"},
		{[]string{"--version", "0.2.0", "--sha256", strings.Repeat("a", 63)}, "--sha256 must be 64 hex digits in lower case"},
		{[]string{"--sha256", strings.Repeat("a", 64)}, "--sha256 needs --version"},
		{[]string{"--check-only", "--version", "0.2.0", "--sha256", strings.Repeat("a", 64)}, "--check-only and --sha256 do not go together"},
		{[]string{"--forward-only", "--reinstall"}, "--forward-only and --reinstall do not go together"},
		{[]string{"--from-dir"}, "--from-dir needs a directory"},
		{[]string{"--config-dir"}, "--config-dir needs a directory"},
		{[]string{"--files"}, "--files needs the names of the configs"},
		{[]string{"--config-dir", "/etc/pullgate"}, "--config-dir needs --files"},
		{[]string{"--files", "listener.toml"}, "--config-dir must be an absolute path"},
		{[]string{"--config-dir", "etc", "--files", "listener.toml"}, "--config-dir must be an absolute path"},
		{[]string{"--config-dir", "/etc/pullgate", "--files", ""}, "--files must be names such as"},
		{[]string{"--config-dir", "/etc/pullgate", "--files", "../x.toml"}, "--files must be names such as"},
		{[]string{"--config-dir", "/etc/pullgate", "--files", "a.toml;id"}, "--files must be names such as"},
		{[]string{"--config-dir", "/etc/pullgate", "--files", "a.toml", "--check-only"}, "does not go with --check-only"},
		{[]string{"--from-dir", "", "--version", "0.2.0", "--verify-with-installed"}, "not an empty word"},
		{[]string{"--from-dir", "rel", "--version", "0.2.0", "--verify-with-installed"}, "--from-dir must be an absolute path"},
		{[]string{"--from-dir", "/rel", "--verify-with-installed"}, "--from-dir needs --version and --verify-with-installed"},
		{[]string{"--from-dir", "/rel", "--version", "0.2.0"}, "--from-dir needs --version and --verify-with-installed"},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.installed(fakePullgate("installed", "pullgate 0.1.0"))
			before := files(t, in.bin)
			r := in.run(tt.args...)
			in.checkFailed(r, 64, tt.want, before)
			if !strings.HasPrefix(r.stderr, "Usage: sh install.sh ") || r.stdout != "" {
				t.Errorf("stdout %q, stderr %q; want the usage on stderr", r.stdout, r.stderr)
			}
			if urls := in.urls(); len(urls) != 0 {
				t.Errorf("curl got %q", urls)
			}
		})
	}
	for _, help := range []string{"--help", "-h"} {
		in := newInstaller(t)
		r := in.run(help)
		if r.code != 0 || !strings.HasPrefix(r.stdout, "Usage: sh install.sh ") || !strings.Contains(r.stdout, "--reinstall") || r.stderr != "" {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q; want 0 and the usage on stdout", help, r.code, r.stdout, r.stderr)
		}
	}
}

// TestInstallDownloadsGh runs a copy of the script whose SHA-256 of gh is
// the one of a fake gh: the script downloads the tarball of gh, checks it,
// takes gh out of it and checks the attestation with it.
func TestInstallDownloadsGh(t *testing.T) {
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	sum := in.ghRelease()
	script := string(readFile(t, in.script))
	pin := regexp.MustCompile(`(?m)^gh_sha256_amd64=[0-9a-f]{64}$`)
	if n := len(pin.FindAllString(script, -1)); n != 1 {
		t.Fatalf("install.sh has %d lines gh_sha256_amd64=, want 1", n)
	}
	in.script = filepath.Join(in.dir, "install-with-fake-gh.sh")
	writeFile(t, in.script, []byte(pin.ReplaceAllString(script, "gh_sha256_amd64="+sum)), 0o600)

	// With a token: only the API call gets it, not the files of the
	// release and not the download of gh.
	token := "made_up_token_" + rand.Text()
	in.env = append(in.env, "GITHUB_TOKEN="+token)
	r := in.run()
	if r.code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	want := append([]string{latestURL}, releaseURLs("0.2.0")...)
	want = append(want, "https://"+ghPath+"2.102.0/gh_2.102.0_linux_amd64.tar.gz")
	if got := in.urls(); !slices.Equal(got, want) {
		t.Errorf("curl got the URLs\n%q\nwant\n%q", got, want)
	}
	wantAuth := []string{latestURL + " Bearer " + token}
	for _, u := range want[1:] {
		wantAuth = append(wantAuth, u+" none")
	}
	if got := in.log("curl-auth"); !slices.Equal(got, wantAuth) {
		t.Errorf("curl got the headers\n%q\nwant\n%q", got, wantAuth)
	}
	env := readEnv(t, filepath.Join(in.logs, "gh-env-attestation"))
	for name, value := range env {
		if strings.Contains(value, token) {
			t.Errorf("the downloaded gh got the token in %s", name)
		}
	}
	if last := in.curlCalls()[len(want)-1]; !slices.Contains(last, maxBig) {
		t.Errorf("the download of gh has no size limit %s: %q", maxBig, last)
	}
	// The gh that ran is the one from the tarball, in the temporary
	// directory.
	args := in.log("gh-args")
	if !in.ghChecked() || len(args) < 3 {
		t.Fatalf("gh attestation verify did not run: %q", args)
	}
	tmp := filepath.Dir(args[2])
	if got, want := in.log("gh-path"), filepath.Join(tmp, "gh", "gh_2.102.0_linux_amd64", "bin", "gh"); len(got) != 1 || got[0] != want {
		t.Errorf("the gh that ran is %q, want %s", got, want)
	}
	if got := files(t, in.bin); got["pullgate"] != "-rwxr-xr-x "+string(fakePullgate("amd64", "pullgate 0.2.0")) {
		t.Errorf("the bin directory holds %q", got)
	}
	in.checkTmpGone()
}

// TestInstallStopsOnSIGTERM sends SIGTERM to the script and its programs,
// as Ctrl-C does with SIGINT, while gh checks the attestation. The script
// exits with 1, installs nothing, and removes its temporary directory.
func TestInstallStopsOnSIGTERM(t *testing.T) {
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.installed(fakePullgate("installed", "pullgate 0.1.0"))
	before := files(t, in.bin)
	marker := filepath.Join(in.dir, "gh-waits")
	in.env = append(in.env, "FAKE_GH_WAIT="+marker)
	cmd := in.command("--gh", in.gh)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("the script ended before gh waited: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("gh did not start to wait")
		}
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		t.Fatal("the script did not stop on SIGTERM")
	}
	if code := cmd.ProcessState.ExitCode(); code != 1 {
		t.Errorf("exit code %d, want 1\nstderr:\n%s", code, stderr.String())
	}
	if want := "pullgate: stopped by a signal; run the script again; nothing was installed (exit 1)"; lastLine(stderr.String()) != want+"\n" && lastLine(stderr.String()) != want {
		t.Errorf("last line %q, want %q", lastLine(stderr.String()), want)
	}
	if after := files(t, in.bin); !maps.Equal(after, before) {
		t.Errorf("the bin directory changed")
	}
	in.checkTmpGone()
}

// functions writes install.sh without its last line, which starts main,
// into dir, so that a test can load its functions with ".". It returns the
// path of the copy.
func functions(t *testing.T, dir string) string {
	t.Helper()
	body, ok := strings.CutSuffix(string(readFile(t, "install.sh")), "\nmain \"$@\"\n")
	if !ok {
		t.Fatal(`install.sh does not end with the line main "$@"`)
	}
	path := filepath.Join(dir, "functions.sh")
	writeFile(t, path, []byte(body+"\n"), 0o600)
	return path
}

// runFunctions runs code with /bin/sh, after it loaded the functions of
// install.sh, with the environment env.
func runFunctions(t *testing.T, lib string, env []string, code string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", ". \"$0\"\n"+code, lib)
	cmd.Env = env
	return runCmd(t, cmd)
}

// TestInstallChecksAsRoot runs the checks of the paths as the script runs
// them as root, with uid 0: then only root may own a path. A test cannot
// make files of root, so it checks that its own files are refused, and
// that the directories of the system pass.
func TestInstallChecksAsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		skipOrFail(t, "the test needs files that root does not own")
	}
	dir := privateDir(t)
	lib := functions(t, dir)
	own := filepath.Join(dir, "own")
	writeFile(t, own, []byte("#!/bin/sh\n"), 0o755)
	env := []string{"PATH=" + os.Getenv("PATH")}
	asRoot := "uid=0\nowners=root\n"
	for _, tt := range []struct {
		code string
		want string // a part of the last line
	}{
		{"check_tree " + own + " own", "pullgate: " + own + " is owned by user " + strconv.Itoa(os.Geteuid()) +
			"; it must be owned by root (fix it with chown, or use another path); nothing was installed (exit 1)\n"},
		{"check_tree " + dir + " shared", "it must be owned by root"},
		{"check_entry /tmp own", "pullgate: group or others can write to /tmp; only root may (fix it with chmod go-w, or use another path); nothing was installed (exit 1)\n"},
	} {
		r := runFunctions(t, lib, env, asRoot+tt.code)
		if r.code != 1 || !strings.Contains(lastLine(r.stderr), tt.want) {
			t.Errorf("%s: exit code %d, stderr %q; want 1 and %q", tt.code, r.code, r.stderr, tt.want)
		}
	}
	// The directories of the system: root owns them, and only /tmp, with
	// the sticky bit, lets others write.
	for _, code := range []string{"check_tree /usr/bin own", "check_tree /tmp shared", "check_tree / own"} {
		path := strings.Fields(code)[1]
		if info, err := os.Lstat(path); err != nil || !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 {
			skipOrFail(t, "%s is not a directory of root", path)
		}
		if r := runFunctions(t, lib, env, asRoot+code); r.code != 0 {
			t.Errorf("%s: exit code %d, stderr %q; want 0", code, r.code, r.stderr)
		}
	}
}

// TestInstallCleansTheEnvironment runs clean_env of the script. It removes
// the variables that change what the programs of the script do, and sets
// LC_ALL=C. As root (a fake id says 0), it also sets the fixed PATH, which
// here is a directory of the test.
func TestInstallCleansTheEnvironment(t *testing.T) {
	dir := privateDir(t)
	lib := functions(t, dir)
	all := append(append([]string{"TAR_OPTIONS"}, loaderVars...), unsafeVars...)
	env := []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=de_DE.UTF-8", "IFS=x"}
	for _, name := range all {
		env = append(env, name+"=/nonexistent/made-up")
	}
	show := `printf '%s|%s|' "$uid" "$owners"; printf '%s|' "$LC_ALL" "${IFS-unset}"`
	for _, name := range all {
		show += `; printf '%s|' "${` + name + `-unset}"`
	}
	wantVars := "C|unset|" + strings.Repeat("unset|", len(all))

	// As this user: PATH stays.
	r := runFunctions(t, lib, env, "clean_env\n"+show+`; printf '%s' "$PATH"`)
	uid := strconv.Itoa(os.Geteuid())
	if want := uid + "|root or user " + uid + "|" + wantVars + os.Getenv("PATH"); r.code != 0 || r.stdout != want {
		t.Errorf("as user %s: exit code %d, stdout %q, stderr %q; want %q", uid, r.code, r.stdout, r.stderr, want)
	}

	// As root: PATH is root_path.
	fakeRoot := filepath.Join(dir, "root-bin")
	mkdir(t, fakeRoot, 0o700)
	writeFile(t, filepath.Join(fakeRoot, "id"), []byte("#!/bin/sh\necho 0\n"), 0o700)
	r = runFunctions(t, lib, env, "root_path="+fakeRoot+"\nclean_env\n"+show+`; printf '%s' "$PATH"`)
	if want := "0|root|" + wantVars + fakeRoot; r.code != 0 || r.stdout != want {
		t.Errorf("as root: exit code %d, stdout %q, stderr %q; want %q", r.code, r.stdout, r.stderr, want)
	}
	// The real script uses the directories of the system.
	if !strings.Contains(string(readFile(t, "install.sh")), "\nroot_path=/usr/sbin:/usr/bin:/sbin:/bin\n") {
		t.Error("install.sh does not set root_path=/usr/sbin:/usr/bin:/sbin:/bin")
	}
}

// TestInstallChecksTheUserID: clean_env stops when id -u fails, or prints
// something that is not a user ID.
func TestInstallChecksTheUserID(t *testing.T) {
	dir := privateDir(t)
	lib := functions(t, dir)
	for i, tt := range []struct {
		id   string // the fake id
		want string
	}{
		{"echo root", "id -u does not print a user ID; check the program id in ROOT"},
		{"echo 0x0", "id -u does not print a user ID; check the program id in ROOT"},
		{"echo ' 0'", "id -u does not print a user ID; check the program id in ROOT"},
		{"echo -1", "id -u does not print a user ID; check the program id in ROOT"},
		{"true", "id -u does not print a user ID; check the program id in ROOT"},
		{"exit 1", "cannot run id -u; check that ROOT has the program id"},
	} {
		fakes := filepath.Join(dir, "fakes"+strconv.Itoa(i))
		mkdir(t, fakes, 0o700)
		writeFile(t, filepath.Join(fakes, "id"), []byte("#!/bin/sh\n"+tt.id+"\n"), 0o700)
		r := runFunctions(t, lib, []string{"PATH=" + os.Getenv("PATH")}, "root_path="+fakes+"\nclean_env\necho passed")
		if want := "pullgate: " + strings.ReplaceAll(tt.want, "ROOT", fakes) + "; nothing was installed (exit 1)\n"; r.code != 1 || lastLine(r.stderr) != want || r.stdout != "" {
			t.Errorf("id that runs %q: exit code %d, stdout %q, stderr %q; want 1 and %q", tt.id, r.code, r.stdout, r.stderr, want)
		}
	}
}

// TestPinnedGhMacOS: install-macos.sh pins the same gh as install.sh, with
// its own SHA-256 for each CPU.
func TestPinnedGhMacOS(t *testing.T) {
	pin := func(file string) []string {
		m := regexp.MustCompile(`(?m)^gh_version=(.+)\ngh_sha256_amd64=([0-9a-f]{64})\ngh_sha256_arm64=([0-9a-f]{64})$`).FindStringSubmatch(string(readFile(t, file)))
		if m == nil {
			t.Fatalf("%s has no gh_version with a SHA-256 for each CPU", file)
		}
		return m[1:]
	}
	linux, mac := pin("install.sh"), pin("install-macos.sh")
	if linux[0] != mac[0] {
		t.Errorf("install.sh pins gh %s, and install-macos.sh pins %s. Fix: move both (docs/releasing.md, \"Move the pinned gh\")", linux[0], mac[0])
	}
	oldest := func(file string) string {
		return regexp.MustCompile(`(?m)^gh_min_version=.*$`).FindString(string(readFile(t, file)))
	}
	if a, b := oldest("install.sh"), oldest("install-macos.sh"); a == "" || a != b {
		t.Errorf("install.sh has %q, and install-macos.sh has %q. Fix: change both together", a, b)
	}
	seen := map[string]bool{}
	for _, sum := range append(linux[1:], mac[1:]...) {
		if seen[sum] {
			t.Errorf("the SHA-256 %s is there twice", sum)
		}
		seen[sum] = true
	}
}

// TestLimitMacOS runs two functions of install-macos.sh: the time limit
// ends a program that hangs, and versions compare by number.
func TestLimitMacOS(t *testing.T) {
	script := string(readFile(t, "install-macos.sh"))
	text := "set -eu\n"
	for _, name := range []string{"at_least", "limit"} {
		f := regexp.MustCompile(`(?ms)^` + name + `\(\) \{\n.*?^\}\n`).FindString(script)
		if f == "" {
			t.Fatalf("install-macos.sh has no function %s", name)
		}
		text += strings.ReplaceAll(f, "/usr/bin/awk", "awk")
	}
	text += `
[ "$(limit 20 echo hi)" = hi ] || echo "the output is lost"
x=0; limit 20 sh -c 'exit 7' || x=$?; [ "$x" = 7 ] || echo "the exit code is $x"
x=0; y=$(limit 1 sleep 30) || x=$?; [ "$x" = 137 ] || echo "a program that hangs: $x$y"
at_least 2.93.0 2.93.0 || echo same
at_least 0.18.0 0.9.0 || echo newer
at_least 3.0.0 2.93.5 || echo major
! at_least 2.92.9 2.93.0 || echo older
! at_least 0.18.1 0.18.10 || echo patch
`
	start := time.Now()
	out, err := exec.Command("/bin/sh", "-c", text).Output()
	if err != nil || len(out) != 0 {
		t.Errorf("%v\n%s", err, out)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("the limit of 1 second took %s", d)
	}
}

// TestPinnedGh: the gh that the script downloads is 2.93.0 or newer, and
// the script has a SHA-256 for each CPU.
func TestPinnedGh(t *testing.T) {
	script := string(readFile(t, "install.sh"))
	value := func(name, pattern string) string {
		m := regexp.MustCompile(`(?m)^`+name+`=(`+pattern+`)$`).FindAllStringSubmatch(script, -1)
		if len(m) != 1 {
			t.Fatalf("install.sh has %d lines %s=%s, want 1", len(m), name, pattern)
		}
		return m[0][1]
	}
	num := `(0|[1-9][0-9]*)`
	version := value("gh_version", num+`\.`+num+`\.`+num)
	if minVersion := value("gh_min_version", num+`\.`+num+`\.`+num); minVersion != "2.93.0" {
		t.Errorf("gh_min_version is %s, want 2.93.0", minVersion)
	}
	var parts [3]int
	for i, s := range strings.Split(version, ".") {
		parts[i], _ = strconv.Atoi(s)
	}
	if parts[0] < 2 || (parts[0] == 2 && parts[1] < 93) {
		t.Errorf("the pinned gh is %s, want 2.93.0 or newer", version)
	}
	if value("gh_sha256_amd64", "[0-9a-f]{64}") == value("gh_sha256_arm64", "[0-9a-f]{64}") {
		t.Error("gh has the same SHA-256 for amd64 and arm64")
	}
}

// skipOrFail skips the test, or fails it when the CI environment variable
// is set: CI has every program that the tests need.
func skipOrFail(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatalf("CI is set, so this test must run, but: "+format, args...)
	}
	t.Skipf(format, args...)
}

// writeFile writes data to path with mode. It holds syscall.ForkLock while
// the file is open, so that no child process that starts at that time
// gets a copy of the descriptor: then running the file would fail with
// "text file busy" (go.dev/issue/22315).
func writeFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	syscall.ForkLock.RLock()
	err := os.WriteFile(path, data, 0o600)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// readEnv reads the output of env into a map.
func readEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	env := map[string]string{}
	for line := range strings.Lines(string(readFile(t, path))) {
		if name, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "="); ok {
			env[name] = value
		}
	}
	return env
}

// lastLine returns the last line of s, with its newline.
func lastLine(s string) string {
	body := strings.TrimSuffix(s, "\n")
	return s[strings.LastIndex(body, "\n")+1:]
}

// windows returns each run of n elements of s.
func windows(s []string, n int) [][]string {
	var w [][]string
	for i := 0; i+n <= len(s); i++ {
		w = append(w, s[i:i+n])
	}
	return w
}

// TestCheckOnlyNotes: --check-only --notes-out writes CHANGELOG.md of the
// checked tarball, and only after every check passed (code6x/pullgate#70).
func TestCheckOnlyNotes(t *testing.T) {
	big := []byte(strings.Repeat("x", 262145))
	for _, c := range []struct {
		name      string
		changelog *tarFile
		ghExit    string
		want      string // the notes; "" is none
		fails     bool
	}{
		{name: "notes", changelog: &tarFile{"CHANGELOG.md", 0o644, []byte(madeUpChangelog)}, want: madeUpChangelog},
		{name: "at the limit", changelog: &tarFile{"CHANGELOG.md", 0o644, big[1:]}, want: string(big[1:])},
		{name: "no CHANGELOG.md", changelog: nil},
		{name: "too big", changelog: &tarFile{"CHANGELOG.md", 0o644, big}},
		{name: "attestation fails", changelog: &tarFile{"CHANGELOG.md", 0o644, []byte(madeUpChangelog)}, ghExit: "1", fails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.releaseWith("0.2.0", says("pullgate 0.2.0"), c.changelog)
			if c.ghExit != "" {
				in.env = append(in.env, "FAKE_GH_EXIT="+c.ghExit)
			}
			notes := filepath.Join(in.dir, "notes.md")
			writeFile(t, notes, []byte("an old notes file\n"), 0o600)
			r := in.run("--check-only", "--gh", in.gh, "--bin-dir", in.bin, "--notes-out", notes)
			if c.fails != (r.code != 0) {
				t.Fatalf("exit %d:\n%s\n%s", r.code, r.stdout, r.stderr)
			}
			got, err := os.ReadFile(notes)
			switch {
			case c.want == "" && !errors.Is(err, fs.ErrNotExist):
				t.Fatalf("want no notes file, got %v %q", err, got)
			case c.want != "" && string(got) != c.want:
				t.Fatalf("notes: %v %q", err, got)
			}
			if told := strings.Contains(r.stdout, "@pullgate notes 0.2.0"); told != (c.want != "") {
				t.Fatalf("@pullgate notes told %v:\n%s", told, r.stdout)
			}
			if !c.fails && !strings.Contains(r.stdout, "@pullgate checked 0.2.0") {
				t.Fatalf("the check must pass:\n%s", r.stdout)
			}
			if _, err := os.Lstat(filepath.Join(in.bin, "CHANGELOG.md")); err == nil {
				t.Fatal("CHANGELOG.md must not be installed")
			}
			in.checkTmpGone()
		})
	}
}

// TestInstallIgnoresTheChangelog: an install takes only pullgate out of
// the tarball, which holds CHANGELOG.md too.
func TestInstallIgnoresTheChangelog(t *testing.T) {
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	if r := in.run("--gh", in.gh, "--bin-dir", in.bin); r.code != 0 {
		t.Fatalf("exit %d:\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if got := files(t, in.bin); len(got) != 1 {
		t.Fatalf("only pullgate is installed, got %v", got)
	}
}

func TestNotesOutUsage(t *testing.T) {
	in := newInstaller(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--notes-out", "/x/notes.md"}, "--notes-out needs --check-only"},
		{[]string{"--check-only", "--notes-out", "notes.md"}, "--notes-out must be an absolute path"},
		{[]string{"--check-only", "--notes-out"}, "--notes-out needs a file"},
	} {
		if r := in.run(c.args...); r.code != 64 || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%q: exit %d, want 64 and %q:\n%s", c.args, r.code, c.want, r.stderr)
		}
	}
}

// verifierPullgate is an installed pullgate 0.1.0 that has the command
// verify-release, as pullgate update installs it: it writes down its
// arguments and the SHA-256 of the file it got, and says that the
// attestation is valid unless $FAKE_VERIFY_EXIT says otherwise.
const verifierPullgate = `#!/bin/sh
echo installed >>"$FAKE_LOGS/pullgate-runs"
case $1 in
version) echo 'pullgate 0.1.0' ;;
verify-release)
	printf '%s\n' "$@" >"$FAKE_LOGS/verify-args"
	sha256sum <"$3" >"$FAKE_LOGS/verify-sum"
	exit "${FAKE_VERIFY_EXIT:-0}"
	;;
*) exit 1 ;;
esac
`

// TestInstallVerifiesWithTheInstalledPullgate: with
// --verify-with-installed, the installed (old) pullgate checks the
// attestation of the new release (pullgate verify-release, DESIGN.md
// sections 16 and 29), with the file that the script hashed, its
// SHA-256 and the gh of --gh. The script never runs gh attestation
// verify itself then.
func TestInstallVerifiesWithTheInstalledPullgate(t *testing.T) {
	for _, checkOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("check-only=%v", checkOnly), func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.installed([]byte(verifierPullgate))
			args := []string{"--gh", in.gh, "--verify-with-installed"}
			if checkOnly {
				args = append(args, "--check-only")
			}
			r := in.run(args...)
			if r.code != 0 {
				t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			name := "pullgate_0.2.0_linux_amd64.tar.gz"
			data, err := os.ReadFile(filepath.Join(in.web, releasePath+"0.2.0", name))
			if err != nil {
				t.Fatal(err)
			}
			sum := fmt.Sprintf("%x", sha256.Sum256(data))
			got := in.log("verify-args")
			if len(got) != 9 || got[0] != "verify-release" || got[1] != "--file" || !strings.HasPrefix(got[2], in.tmp+"/") ||
				filepath.Base(got[2]) != name || got[3] != "--bundle" || filepath.Base(got[4]) != "pullgate_0.2.0.sigstore.json" ||
				got[5] != "--sha256" || got[6] != sum || got[7] != "--gh" || got[8] != in.gh {
				t.Fatalf("verify-release got %q", got)
			}
			if s := in.log("verify-sum"); len(s) != 1 || !strings.HasPrefix(s[0], sum+" ") {
				t.Fatalf("verify-release read a file with the SHA-256 %q, want %s", s, sum)
			}
			for _, call := range in.log("gh") {
				if call != "--version" {
					t.Errorf("the script ran gh %s itself; only the installed pullgate may check", call)
				}
			}
			if !strings.Contains(r.stdout, "with the installed "+in.bin+"/pullgate (verify-release, gh 2.102.0).") {
				t.Errorf("stdout does not name the installed verifier:\n%s", r.stdout)
			}
			want := "pullgate 0.2.0"
			if checkOnly {
				want = "pullgate 0.1.0"
			}
			if out, _ := exec.CommandContext(t.Context(), filepath.Join(in.bin, "pullgate"), "version").Output(); strings.TrimSpace(string(out)) != want {
				t.Errorf("the bin directory has %q, want %q", out, want)
			}
			in.checkTmpGone()
		})
	}
}

// TestInstallVerifyWithInstalledDenies: a refusal of the installed
// pullgate installs nothing and runs no new file; without an installed
// pullgate, --verify-with-installed stops before any download.
func TestInstallVerifyWithInstalledDenies(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		in := newInstaller(t)
		in.latest("v0.2.0")
		in.release("0.2.0", says("pullgate 0.2.0"))
		in.installed([]byte(verifierPullgate))
		in.env = append(in.env, "FAKE_VERIFY_EXIT=1")
		before := files(t, in.bin)
		r := in.run("--gh", in.gh, "--verify-with-installed")
		in.checkFailed(r, 1, "verify-release refused pullgate_0.2.0_linux_amd64.tar.gz", before)
		if runs := in.log("pullgate-runs"); slices.ContainsFunc(runs, func(s string) bool { return s != "installed" }) {
			t.Errorf("a new copy of pullgate ran: %q", runs)
		}
	})
	t.Run("no installed pullgate", func(t *testing.T) {
		in := newInstaller(t)
		in.latest("v0.2.0")
		in.release("0.2.0", says("pullgate 0.2.0"))
		r := in.run("--gh", in.gh, "--verify-with-installed")
		in.checkFailed(r, 1, "--verify-with-installed needs an installed pullgate", map[string]string{})
		if urls := in.urls(); len(urls) != 0 {
			t.Errorf("curl got %q before the check", urls)
		}
	})
}

// fromDir copies the files of the release version on the fake GitHub
// into a new private directory, as pullgate update does through its
// release source, and returns it.
func (in *installer) fromDir(version string) string {
	in.t.Helper()
	dir := filepath.Join(in.dir, "release")
	mkdir(in.t, dir, 0o700)
	for _, n := range []string{"pullgate_" + version + "_linux_amd64.tar.gz", "SHA256SUMS", "pullgate_" + version + ".sigstore.json"} {
		writeFile(in.t, filepath.Join(dir, n), readFile(in.t, filepath.Join(in.web, releasePath+version, n)), 0o600)
	}
	return dir
}

// TestInstallFromDir: with --from-dir (pullgate update, which gets the
// files through its release source, DESIGN.md section 31), the script
// downloads nothing and does every check on the files of the directory:
// the SHA-256, the attestation through the installed pullgate, the new
// version.
func TestInstallFromDir(t *testing.T) {
	for _, checkOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("check-only=%v", checkOnly), func(t *testing.T) {
			in := newInstaller(t)
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.installed([]byte(verifierPullgate))
			dir := in.fromDir("0.2.0")
			args := []string{"--gh", in.gh, "--verify-with-installed", "--from-dir", dir, "--version", "0.2.0"}
			if checkOnly {
				args = append(args, "--check-only")
			}
			r := in.run(args...)
			if r.code != 0 {
				t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			if urls := in.urls(); len(urls) != 0 {
				t.Errorf("curl got %q; --from-dir downloads nothing", urls)
			}
			if !strings.Contains(r.stdout, "@pullgate version 0.2.0 normal") || !strings.Contains(r.stdout, "@pullgate fetched 0.2.0") {
				t.Errorf("stdout:\n%s", r.stdout)
			}
			if got := in.log("verify-args"); len(got) < 3 || !strings.HasPrefix(got[2], in.tmp+"/") {
				t.Errorf("verify-release did not check the copy in the temporary directory: %q", got)
			}
			want := "pullgate 0.2.0"
			if checkOnly {
				want = "pullgate 0.1.0"
			}
			if out, _ := exec.CommandContext(t.Context(), filepath.Join(in.bin, "pullgate"), "version").Output(); strings.TrimSpace(string(out)) != want {
				t.Errorf("the bin directory has %q, want %q", out, want)
			}
			in.checkTmpGone()
		})
	}
}

// TestInstallFromDirNewerOnDisk: when the binary on disk became newer
// than the release that pullgate update found (installed by hand
// meanwhile), --check-only says up to date and offers no downgrade.
func TestInstallFromDirNewerOnDisk(t *testing.T) {
	in := newInstaller(t)
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.installed([]byte(strings.Replace(verifierPullgate, "pullgate 0.1.0", "pullgate 0.3.0", 1)))
	dir := in.fromDir("0.2.0")
	r := in.run("--gh", in.gh, "--verify-with-installed", "--from-dir", dir, "--version", "0.2.0", "--check-only")
	if r.code != 0 || !strings.Contains(r.stdout, "@pullgate up-to-date 0.3.0") || strings.Contains(r.stdout, "@pullgate checked") {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
}

// TestInstallFromDirDenies: a file that is missing, a link, too large or
// changed, or a directory that others can write, installs nothing.
func TestInstallFromDirDenies(t *testing.T) {
	tarball := "pullgate_0.2.0_linux_amd64.tar.gz"
	for _, tt := range []struct {
		name string
		set  func(in *installer, dir string)
		want string
	}{
		{"no bundle", func(_ *installer, dir string) { _ = os.Remove(filepath.Join(dir, "pullgate_0.2.0.sigstore.json")) }, "pullgate_0.2.0.sigstore.json is not a file"},
		{"a link", func(in *installer, dir string) {
			p := filepath.Join(dir, "SHA256SUMS")
			_ = os.Remove(p)
			if err := os.Symlink(filepath.Join(in.web, releasePath+"0.2.0", "SHA256SUMS"), p); err != nil {
				in.t.Fatal(err)
			}
		}, "SHA256SUMS is not a file"},
		{"too large", func(in *installer, dir string) {
			writeFile(in.t, filepath.Join(dir, "SHA256SUMS"), bytes.Repeat([]byte("x"), 1048577), 0o600)
		}, "is larger than 1048576 bytes"},
		{"a changed tarball", func(in *installer, dir string) {
			writeFile(in.t, filepath.Join(dir, tarball), []byte("changed"), 0o600)
		}, "is not the one in SHA256SUMS"},
		{"writable by others", func(in *installer, dir string) { chmod(in.t, dir, 0o777) }, "group or others can write to"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t)
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.installed([]byte(verifierPullgate))
			dir := in.fromDir("0.2.0")
			tt.set(in, dir)
			before := files(t, in.bin)
			r := in.run("--gh", in.gh, "--verify-with-installed", "--from-dir", dir, "--version", "0.2.0")
			in.checkFailed(r, 1, tt.want, before)
			if urls := in.urls(); len(urls) != 0 {
				t.Errorf("curl got %q", urls)
			}
		})
	}
}

// pinFakeGh serves the fake gh as the pinned gh release, and puts its
// SHA-256 into the copy of the script.
func (in *installer) pinFakeGh() {
	in.t.Helper()
	sum := in.ghRelease()
	pin := regexp.MustCompile(`(?m)^gh_sha256_amd64=[0-9a-f]{64}$`)
	script := string(readFile(in.t, in.script))
	if n := len(pin.FindAllString(script, -1)); n != 1 {
		in.t.Fatalf("install.sh has %d lines gh_sha256_amd64=, want 1", n)
	}
	writeFile(in.t, in.script, []byte(pin.ReplaceAllString(script, "gh_sha256_amd64="+sum)), 0o600)
}

// hostGhFake is the fake gh as the gh of the host. Its version comes from
// $FAKE_HOST_GH_VERSION, so that it can differ from the pinned gh.
var hostGhFake = strings.ReplaceAll(fakeGh, "FAKE_GH_VERSION", "FAKE_HOST_GH_VERSION")

// TestInstallHostGh: without --gh, the script uses the gh of the host when
// only root (here: the test user) can change it and it is 2.93.0 or newer.
// A missing gh, a gh that is too old, and a gh with no version that the
// script can read get the pinned gh. A gh of the host that another user
// can change stops the script before any download.
func TestInstallHostGh(t *testing.T) {
	ghURL := "https://" + ghPath + "2.102.0/gh_2.102.0_linux_amd64.tar.gz"
	for _, tt := range []struct {
		name   string
		host   bool     // make the gh of the host
		env    []string // for the script
		pinned bool     // the pinned gh is downloaded and checks
		say    string   // a line of the output; HOST is the gh of the host
	}{
		{"good", true, []string{"FAKE_HOST_GH_VERSION=2.106.1"}, false, "Using the host's gh to check the attestation: HOST, gh 2.106.1."},
		{"exactly the minimum", true, []string{"FAKE_HOST_GH_VERSION=2.93.0"}, false, "Using the host's gh to check the attestation: HOST, gh 2.93.0."},
		{"missing", false, nil, true, "Using the pinned gh to check the attestation: "},
		{"too old", true, []string{"FAKE_HOST_GH_VERSION=2.45.0"}, true, "The host's gh HOST is gh 2.45.0, older than 2.93.0, so the script uses the pinned gh 2.102.0."},
		{"no readable version", true, []string{"FAKE_HOST_GH_VERSION=2.93.0-rc.1"}, true, "The host's gh HOST prints no version that the script can read, so the script uses the pinned gh 2.102.0."},
		{"version fails", true, []string{"FAKE_HOST_GH_VERSION_EXIT=3"}, true, "The host's gh HOST prints no version that the script can read"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.pinFakeGh()
			if tt.host {
				writeFile(t, in.hostGh, []byte(hostGhFake), 0o755)
			}
			in.env = append(in.env, tt.env...)
			r := in.run()
			if r.code != 0 {
				t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			if say := strings.ReplaceAll(tt.say, "HOST", in.hostGh); !strings.Contains(r.stdout, say) {
				t.Errorf("the output has no %q:\n%s", say, r.stdout)
			}
			if got := slices.Contains(in.urls(), ghURL); got != tt.pinned {
				t.Errorf("gh downloaded: %v, want %v (URLs %q)", got, tt.pinned, in.urls())
			}
			// gh-path holds the path of the last gh that ran: the one that
			// checked the attestation.
			args := in.log("gh-args")
			if !in.ghChecked() || len(args) < 3 {
				t.Fatalf("gh attestation verify did not run: %q", args)
			}
			want := in.hostGh
			if tt.pinned {
				want = filepath.Join(filepath.Dir(args[2]), "gh", "gh_2.102.0_linux_amd64", "bin", "gh")
				if !strings.Contains(r.stdout, "Using the pinned gh to check the attestation: "+want+", gh 2.102.0.") {
					t.Errorf("the output does not name the pinned gh %s:\n%s", want, r.stdout)
				}
			}
			if got := in.log("gh-path"); len(got) != 1 || got[0] != want {
				t.Errorf("the gh that checked is %q, want %s", got, want)
			}
			if got := files(t, in.bin); got["pullgate"] != "-rwxr-xr-x "+string(fakePullgate("amd64", "pullgate 0.2.0")) {
				t.Errorf("the bin directory holds %q", got)
			}
		})
	}
}

// fakeStat is a stat that says that the file $FAKE_STAT_OTHER is owned by
// user 4242. A test cannot make a file of another user.
const fakeStat = `#!/bin/sh
if [ "$3" = "$FAKE_STAT_OTHER" ]; then
	echo "4242 755"
	exit 0
fi
exec REAL "$@"
`

// TestInstallHostGhDenies: a gh of the host that another user can change,
// that another user owns, or that is a link or not a file, stops the
// script before any download. --gh still wins over the gh of the host.
func TestInstallHostGhDenies(t *testing.T) {
	realStat, err := exec.LookPath("stat")
	if err != nil {
		skipOrFail(t, "stat is not installed")
	}
	for _, tt := range []struct {
		name  string
		setup func(in *installer)
		want  string // HOST is the gh of the host
	}{
		{"others can write", func(in *installer) {
			writeFile(t, in.hostGh, []byte(hostGhFake), 0o755)
			chmod(t, in.hostGh, 0o757)
		}, "group or others can write to HOST; only root or user " + strconv.Itoa(os.Geteuid()) + " may (fix it with chmod go-w, or use another path)"},
		{"group can write", func(in *installer) {
			writeFile(t, in.hostGh, []byte(hostGhFake), 0o755)
			chmod(t, in.hostGh, 0o775)
		}, "group or others can write to HOST"},
		{"directory others can write", func(in *installer) {
			writeFile(t, in.hostGh, []byte(hostGhFake), 0o755)
			chmod(t, filepath.Dir(in.hostGh), 0o777)
		}, "group or others can write to " + "HOSTDIR"},
		{"another user's", func(in *installer) {
			writeFile(t, in.hostGh, []byte(hostGhFake), 0o755)
			writeFile(t, filepath.Join(in.fakes, "stat"), []byte(strings.ReplaceAll(fakeStat, "REAL", realStat)), 0o700)
			in.env = append(in.env, "FAKE_STAT_OTHER="+in.hostGh)
		}, "HOST is owned by user 4242; it must be owned by root or user " + strconv.Itoa(os.Geteuid())},
		{"a link", func(in *installer) {
			if err := os.Symlink(in.gh, in.hostGh); err != nil {
				t.Fatal(err)
			}
		}, "HOST is a link or not a file; put the gh program file itself there, or give its path with --gh (for /update: gh in [updates] of /etc/pullgate/listener.toml)"},
		{"a directory", func(in *installer) { mkdir(t, in.hostGh, 0o700) }, "HOST is a link or not a file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.pinFakeGh()
			in.installed(fakePullgate("installed", "pullgate 0.1.0"))
			tt.setup(in)
			before := files(t, in.bin)
			r := in.run()
			want := strings.ReplaceAll(strings.ReplaceAll(tt.want, "HOSTDIR", filepath.Dir(in.hostGh)), "HOST", in.hostGh)
			in.checkFailed(r, 1, want, before)
			if urls := in.urls(); len(urls) != 0 {
				t.Errorf("curl ran before the check of the gh of the host: %q", urls)
			}
			if ran := in.log("gh-path"); ran != nil {
				t.Errorf("a gh ran: %q", ran)
			}
		})
	}
	// --gh wins: the bad gh of the host is not looked at.
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	writeFile(t, in.hostGh, []byte(hostGhFake), 0o755)
	chmod(t, in.hostGh, 0o757)
	if r := in.run("--gh", in.gh); r.code != 0 {
		t.Fatalf("with --gh: exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	} else if !strings.Contains(r.stdout, "Using the gh of --gh to check the attestation: "+in.gh+", gh 2.102.0.") {
		t.Errorf("with --gh, the output does not name it:\n%s", r.stdout)
	}
}

// TestInstallHostGhInALinkedFolder: the folder of the gh of the host is
// resolved, as for --gh, so a link in the folder path is fine when the
// real folders are safe, and the output names the real path.
func TestInstallHostGhInALinkedFolder(t *testing.T) {
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	writeFile(t, in.hostGh, []byte(hostGhFake), 0o755)
	link := filepath.Join(in.dir, "linked")
	if err := os.Symlink(filepath.Dir(in.hostGh), link); err != nil {
		t.Fatal(err)
	}
	writeFile(t, in.script, hostGhScript(t, filepath.Join(link, "gh"), in.keep), 0o600)
	in.env = append(in.env, "FAKE_HOST_GH_VERSION=2.106.1")
	r := in.run()
	if r.code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	if want := "Using the host's gh to check the attestation: " + in.hostGh + ", gh 2.106.1."; !strings.Contains(r.stdout, want) {
		t.Errorf("the output has no %q:\n%s", want, r.stdout)
	}
}

// TestInstallGitHubToken checks the token of GITHUB_TOKEN: it goes only to
// the calls of https://api.github.com/, through a curl config on stdin,
// never on the command line of curl and never in the output. Without
// GITHUB_TOKEN, no call has the header and curl runs as before.
func TestInstallGitHubToken(t *testing.T) {
	token := "made_up_token_" + rand.Text()
	for _, tc := range []struct {
		name  string
		token bool
		args  []string
		api   string
	}{
		{"the newest release, a token", true, nil, latestURL},
		{"--version, a token", true, []string{"--version", "0.2.0"}, tagURL("0.2.0")},
		{"the newest release, no token", false, nil, latestURL},
		{"--version, no token", false, []string{"--version", "0.2.0"}, tagURL("0.2.0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			if tc.token {
				in.env = append(in.env, "GITHUB_TOKEN="+token)
			}
			r := in.run(append([]string{"--gh", in.gh}, tc.args...)...)
			if r.code != 0 {
				t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			if strings.Contains(r.stdout+r.stderr, token) {
				t.Error("the output of the script shows the token")
			}
			wantURLs := append([]string{tc.api}, releaseURLs("0.2.0")...)
			if got := in.urls(); !slices.Equal(got, wantURLs) {
				t.Fatalf("curl got the URLs\n%q\nwant\n%q", got, wantURLs)
			}
			auth := "none"
			if tc.token {
				auth = "Bearer " + token
			}
			wantAuth := []string{tc.api + " " + auth}
			for _, u := range wantURLs[1:] {
				wantAuth = append(wantAuth, u+" none")
			}
			if got := in.log("curl-auth"); !slices.Equal(got, wantAuth) {
				t.Errorf("curl got the headers\n%q\nwant\n%q", got, wantAuth)
			}
			for i, call := range in.curlCalls() {
				line := strings.Join(call, " ")
				if strings.Contains(line, token) || strings.Contains(line, "Authorization") {
					t.Errorf("call %d of curl has the token or the header on its command line", i)
				}
				hasConfig := slices.Contains(call, "--config")
				if want := tc.token && i == 0; hasConfig != want {
					t.Errorf("call %d of curl: --config is %v, want %v: %q", i, hasConfig, want, call)
				}
				if call[0] != "-q" {
					t.Errorf("call %d of curl does not start with -q: %q", i, call)
				}
			}
			ran := in.log("curl-version") != nil
			if ran != tc.token {
				t.Errorf("curl --version ran: %v, want %v (only with a token)", ran, tc.token)
			}
			said := strings.Contains(r.stdout, "GITHUB_TOKEN is set")
			if said != tc.token {
				t.Errorf("the script says that GITHUB_TOKEN is set: %v, want %v\n%s", said, tc.token, r.stdout)
			}
		})
	}
}

// TestInstallGitHubTokenDenies refuses a GITHUB_TOKEN that could break the
// config line of curl, or that an old curl could send to another host
// or port after a redirect. Nothing is downloaded then, and the error does not
// show the token.
func TestInstallGitHubTokenDenies(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string
		curl  string
		want  string
	}{
		{"a quote", `made_up"token`, "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a new line", "made_up\ntoken", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a space", "made up", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a backslash", `made_up\token`, "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"too long", strings.Repeat("a", 2049), "", "GITHUB_TOKEN is longer than 2048 characters"},
		{"a slash", "made_up/token", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a hash", "made_up#token", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a tab", "made_up\ttoken", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a carriage return", "made_up_token\r", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a letter not in ASCII", "made_upétoken", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a line separator", "made_up\u2028token", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a no-break space", "made_up\u00a0token", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a single quote", "made_up'token", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"an equals sign", "made_up=token", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"a colon", "made_up:token", "", "GITHUB_TOKEN has a character that a GitHub token does not have"},
		{"an old curl", "made_up_token", "7.82.0", "curl 7.82.0 is older than 7.83.0"},
		{"a curl with no version", "made_up_token", "unknown", "cannot read the version of curl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.env = append(in.env, "GITHUB_TOKEN="+tc.token)
			if tc.curl != "" {
				in.env = append(in.env, "FAKE_CURL_VERSION="+tc.curl)
			}
			before := files(t, in.bin)
			r := in.run("--gh", in.gh)
			in.checkFailed(r, 1, tc.want, before)
			if strings.Contains(r.stdout+r.stderr, tc.token) {
				t.Error("the output of the script shows the token")
			}
			if urls := in.urls(); len(urls) != 0 {
				t.Errorf("curl got %q", urls)
			}
		})
	}
	// The longest token that passes: 2048 characters.
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.env = append(in.env, "GITHUB_TOKEN="+strings.Repeat("a", 2048), "FAKE_CURL_VERSION=7.83.0")
	if r := in.run("--gh", in.gh); r.code != 0 {
		t.Errorf("a token of 2048 characters and curl 7.83.0: exit code %d\nstderr:\n%s", r.code, r.stderr)
	}
}

// TestInstallJobToken: the token of a GitHub Actions job is longer than
// 255 characters and has dots (issue #166). install.sh takes it, and only
// the API call gets it, whole.
func TestInstallJobToken(t *testing.T) {
	part := func(n int) string { return strings.Repeat("aZ9_-", n/5+1)[:n] }
	token := "ghs_" + part(36) + "." + part(200) + "." + part(135)
	if len(token) != 377 {
		t.Fatalf("the made-up token has %d characters", len(token))
	}
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.env = append(in.env, "GITHUB_TOKEN="+token)
	r := in.run("--gh", in.gh)
	if r.code != 0 {
		t.Fatalf("exit code %d\nstderr:\n%s", r.code, r.stderr)
	}
	if strings.Contains(r.stdout+r.stderr, token) {
		t.Error("the output of the script shows the token")
	}
	want := []string{latestURL + " Bearer " + token}
	for _, u := range releaseURLs("0.2.0") {
		want = append(want, u+" none")
	}
	if got := in.log("curl-auth"); !slices.Equal(got, want) {
		t.Errorf("curl got the headers\n%q\nwant only the API call with the whole token", got)
	}
}

// keptFiles returns the files of the kept gh folder, as files does, by
// path in it.
func (in *installer) keptFiles() map[string]string {
	in.t.Helper()
	out := map[string]string{}
	if _, err := os.Lstat(in.keep); errors.Is(err, fs.ErrNotExist) {
		return out
	}
	err := filepath.WalkDir(in.keep, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(in.keep, p)
		v := fi.Mode().String()
		if fi.Mode().IsRegular() {
			v += " " + string(readFile(in.t, p))
		}
		out[rel] = v
		return nil
	})
	if err != nil {
		in.t.Fatal(err)
	}
	return out
}

// TestInstallKeepsGh: a good run that downloaded the pinned gh keeps it
// at gh_keep_dir/VERSION/gh with its SHA-256, in folders of mode 0755, and
// removes the copies of other versions. The next run, and the check of
// /update (--check-only --verify-with-installed), use the kept copy and
// download no gh.
func TestInstallKeepsGh(t *testing.T) {
	ghURL := "https://" + ghPath + "2.102.0/gh_2.102.0_linux_amd64.tar.gz"
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.pinFakeGh()
	// Copies of an older pin, and a folder of a run that stopped.
	mkdir(t, filepath.Dir(in.keep), 0o755)
	mkdir(t, in.keep, 0o755)
	mkdir(t, filepath.Join(in.keep, "2.93.0"), 0o755)
	writeFile(t, filepath.Join(in.keep, "2.93.0", "gh"), []byte("old"), 0o755)
	mkdir(t, filepath.Join(in.keep, ".new.abcdefgh"), 0o700)
	r := in.run()
	if r.code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(fakeGh)))
	want := map[string]string{
		".":                 "drwxr-xr-x",
		"2.102.0":           "drwxr-xr-x",
		"2.102.0/gh":        "-rwxr-xr-x " + fakeGh,
		"2.102.0/gh.sha256": "-rw-r--r-- " + sum + "\n",
	}
	if got := in.keptFiles(); !maps.Equal(got, want) {
		t.Errorf("the kept folder holds\n%q\nwant\n%q", got, want)
	}
	if fi, err := os.Stat(filepath.Dir(in.keep)); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the folder of the kept gh: %v, %v", fi, err)
	}
	if !strings.Contains(r.stdout, "Kept the pinned gh 2.102.0 as "+in.keep+"/2.102.0/gh (SHA-256 "+sum+").") {
		t.Errorf("the output does not say that gh is kept:\n%s", r.stdout)
	}
	kept := filepath.Join(in.keep, "2.102.0", "gh")

	// The next run uses the kept copy: no download of gh.
	in.latest("v0.3.0")
	in.release("0.3.0", says("pullgate 0.3.0"))
	_ = os.Remove(filepath.Join(in.logs, "curl"))
	r = in.run()
	if r.code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	if slices.Contains(in.urls(), ghURL) {
		t.Errorf("gh was downloaded again: %q", in.urls())
	}
	if got := in.log("gh-path"); len(got) != 1 || got[0] != kept {
		t.Errorf("the gh that checked is %q, want the kept %s", got, kept)
	}
	if !strings.Contains(r.stdout, "Using the kept pinned gh to check the attestation: "+kept+", gh 2.102.0.") {
		t.Errorf("the output does not name the kept gh:\n%s", r.stdout)
	}

	// The check of /update: the installed pullgate checks with the kept
	// gh, and no gh is downloaded.
	in.latest("v0.4.0")
	in.release("0.4.0", says("pullgate 0.4.0"))
	in.installed([]byte(verifierPullgate))
	_ = os.Remove(filepath.Join(in.logs, "curl"))
	r = in.run("--check-only", "--verify-with-installed")
	if r.code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	if slices.Contains(in.urls(), ghURL) {
		t.Errorf("the check of /update downloaded gh: %q", in.urls())
	}
	if got := in.log("verify-args"); len(got) != 9 || got[7] != "--gh" || got[8] != kept {
		t.Errorf("verify-release got %q, want --gh %s", got, kept)
	}
	if got := in.keptFiles(); !maps.Equal(got, want) {
		t.Errorf("the kept folder holds\n%q\nwant\n%q", got, want)
	}
	in.checkTmpGone()
}

// TestInstallKeptGhDenies: a kept copy that changed, that another user
// can change, that is a link, or whose record is bad is not used and
// never runs: the script downloads the pinned gh, checks it, and replaces
// the copy. A wrong SHA-256 of the download keeps nothing, and a failed
// run removes no older copy.
func TestInstallKeptGhDenies(t *testing.T) {
	for _, tt := range []struct {
		name  string
		spoil func(t *testing.T, in *installer, dir, marker string)
	}{
		{"changed", func(t *testing.T, _ *installer, dir, marker string) {
			writeFile(t, filepath.Join(dir, "gh"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
		}},
		{"others can write the file", func(t *testing.T, _ *installer, dir, marker string) {
			gh := filepath.Join(dir, "gh")
			writeFile(t, gh, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
			writeFile(t, filepath.Join(dir, "gh.sha256"), fmt.Appendf(nil, "%x\n", sha256.Sum256(readFile(t, gh))), 0o644)
			chmod(t, gh, 0o777)
		}},
		{"others can write the folder", func(t *testing.T, _ *installer, dir, marker string) {
			gh := filepath.Join(dir, "gh")
			writeFile(t, gh, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
			writeFile(t, filepath.Join(dir, "gh.sha256"), fmt.Appendf(nil, "%x\n", sha256.Sum256(readFile(t, gh))), 0o644)
			chmod(t, dir, 0o777)
		}},
		{"a link", func(t *testing.T, in *installer, dir, marker string) {
			other := filepath.Join(in.dir, "other-gh")
			writeFile(t, other, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
			writeFile(t, filepath.Join(dir, "gh.sha256"), fmt.Appendf(nil, "%x\n", sha256.Sum256(readFile(t, other))), 0o644)
			if err := os.Remove(filepath.Join(dir, "gh")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, filepath.Join(dir, "gh")); err != nil {
				t.Fatal(err)
			}
		}},
		{"not a program", func(t *testing.T, _ *installer, dir, marker string) {
			gh := filepath.Join(dir, "gh")
			writeFile(t, gh, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o644)
			writeFile(t, filepath.Join(dir, "gh.sha256"), fmt.Appendf(nil, "%x\n", sha256.Sum256(readFile(t, gh))), 0o644)
		}},
		{"a record with more lines", func(t *testing.T, _ *installer, dir, marker string) {
			gh := filepath.Join(dir, "gh")
			writeFile(t, gh, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
			writeFile(t, filepath.Join(dir, "gh.sha256"), fmt.Appendf(nil, "%x\nmore\n", sha256.Sum256(readFile(t, gh))), 0o644)
		}},
		{"a bad record", func(t *testing.T, _ *installer, dir, marker string) {
			writeFile(t, filepath.Join(dir, "gh"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755)
			writeFile(t, filepath.Join(dir, "gh.sha256"), []byte("none\n"), 0o644)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t)
			in.latest("v0.2.0")
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.pinFakeGh()
			if r := in.run(); r.code != 0 {
				t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			good := in.keptFiles()
			dir := filepath.Join(in.keep, "2.102.0")
			marker := filepath.Join(in.dir, "ran")
			tt.spoil(t, in, dir, marker)
			_ = os.Remove(filepath.Join(in.logs, "curl"))
			r := in.run("--reinstall")
			if r.code != 0 {
				t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("a kept gh that fails a check ran")
			}
			if !slices.Contains(in.urls(), "https://"+ghPath+"2.102.0/gh_2.102.0_linux_amd64.tar.gz") {
				t.Errorf("the pinned gh was not downloaded: %q", in.urls())
			}
			if !strings.Contains(r.stdout, "Not using the kept gh: ") || !strings.Contains(r.stdout, "Replacing the kept gh in "+dir) {
				t.Errorf("the output does not say why the kept gh is not used:\n%s", r.stdout)
			}
			if got := in.keptFiles(); !maps.Equal(got, good) {
				t.Errorf("the kept folder holds\n%q\nwant\n%q", got, good)
			}
		})
	}

	// A wrong SHA-256 of the download stops the run and keeps nothing; a
	// failed run removes no older copy.
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.ghRelease() // the pin of the script is the real one, so it does not match
	mkdir(t, filepath.Dir(in.keep), 0o755)
	mkdir(t, in.keep, 0o755)
	mkdir(t, filepath.Join(in.keep, "2.93.0"), 0o755)
	r := in.run()
	if r.code != 1 || !strings.Contains(r.stderr, "is not the one in this script") {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	if got, want := in.keptFiles(), map[string]string{".": "drwxr-xr-x", "2.93.0": "drwxr-xr-x"}; !maps.Equal(got, want) {
		t.Errorf("after a wrong SHA-256 the kept folder holds %q, want %q", got, want)
	}
	in.checkTmpGone()
}

// TestInstallKeptGhInALinkedFolder: when the keep folder is a link, its
// copy is not used and nothing is kept there; pullgate refuses such a
// path too (internal/ghkeep), so both agree.
func TestInstallKeptGhInALinkedFolder(t *testing.T) {
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.pinFakeGh()
	real := filepath.Join(in.dir, "real-keep")
	mkdir(t, real, 0o755)
	mkdir(t, filepath.Join(real, "2.102.0"), 0o755)
	marker := filepath.Join(in.dir, "ran")
	gh := []byte("#!/bin/sh\ntouch " + marker + "\n")
	writeFile(t, filepath.Join(real, "2.102.0", "gh"), gh, 0o755)
	writeFile(t, filepath.Join(real, "2.102.0", "gh.sha256"), fmt.Appendf(nil, "%x\n", sha256.Sum256(gh)), 0o644)
	mkdir(t, filepath.Dir(in.keep), 0o755)
	if err := os.Symlink(real, in.keep); err != nil {
		t.Fatal(err)
	}
	r := in.run()
	if r.code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the gh in a linked keep folder ran")
	}
	if !strings.Contains(r.stdout, "Warning: the pinned gh is not kept: "+in.keep+" is a link") {
		t.Errorf("the output does not warn about the link:\n%s", r.stdout)
	}
	if got := files(t, filepath.Join(real, "2.102.0")); got["gh"] != "-rwxr-xr-x "+string(gh) {
		t.Errorf("the linked folder was changed: %q", got)
	}
}

// TestInstallGhInTheKeptFolder: a --gh in the folder of the kept gh is
// checked as a kept copy, so a changed copy does not run when it is
// named either.
func TestInstallGhInTheKeptFolder(t *testing.T) {
	in := newInstaller(t)
	in.latest("v0.2.0")
	in.release("0.2.0", says("pullgate 0.2.0"))
	in.pinFakeGh()
	if r := in.run(); r.code != 0 {
		t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	kept := filepath.Join(in.keep, "2.102.0", "gh")
	if r := in.run("--reinstall", "--gh", kept); r.code != 0 {
		t.Fatalf("a good kept copy as --gh: exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	// A version folder that is a link to a folder with a good-looking
	// copy: refused, also though --gh resolves the link.
	marker := filepath.Join(in.dir, "ran")
	other := filepath.Join(in.dir, "other")
	mkdir(t, other, 0o755)
	bad := []byte("#!/bin/sh\ntouch " + marker + "\n")
	writeFile(t, filepath.Join(other, "gh"), bad, 0o755)
	writeFile(t, filepath.Join(other, "gh.sha256"), fmt.Appendf(nil, "%x\n", sha256.Sum256(bad)), 0o644)
	if err := os.Symlink(other, filepath.Join(in.keep, "2.102.1")); err != nil {
		t.Fatal(err)
	}
	before := files(t, in.bin)
	r := in.run("--reinstall", "--gh", filepath.Join(in.keep, "2.102.1", "gh"))
	in.checkFailed(r, 1, "is in the folder of the kept pinned gh, but it is not a kept copy that passes its checks", before)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a gh behind a linked version folder ran")
	}
	writeFile(t, kept, bad, 0o755)
	r = in.run("--reinstall", "--gh", kept)
	in.checkFailed(r, 1, "--gh "+kept+" is in the folder of the kept pinned gh, but it is not a kept copy that passes its checks", before)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a changed kept copy named by --gh ran")
	}
}

// TestInstallAsksAboutTheConfigs: with --config-dir and --files (pullgate
// update), the new pullgate reads the configs of the host before it is in
// the bin directory. Every answer but "ok" installs nothing.
func TestInstallAsksAboutTheConfigs(t *testing.T) {
	for _, tt := range []struct{ name, script, want string }{
		{"ok", "echo ok", ""},
		{"refused", "echo 'refused: a.toml: [watch] paths. Fix: use gate/**'", "pullgate 0.2.0 refuses a config of this host: a.toml: [watch] paths. Fix: use gate/**"},
		{"an error", "echo ok; exit 1", "could not check the configs of this host"},
		{"no answer", ":", "no clear answer about the configs"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := newInstaller(t)
			in.release("0.2.0", func(string) []byte {
				return []byte("#!/bin/sh\ncase $1 in\nversion) echo pullgate 0.2.0 ;;\ncheck-configs) echo \"$*\" >>\"$FAKE_LOGS/configs\"; " + tt.script + " ;;\nesac\n")
			})
			in.installed([]byte(verifierPullgate))
			dir := in.fromDir("0.2.0")
			before := files(t, in.bin)
			args := []string{"--gh", in.gh, "--verify-with-installed", "--from-dir", dir, "--version", "0.2.0", "--config-dir", "/etc/pullgate", "--files", "listener.toml,a.toml"}
			r := in.run(args...)
			if got := in.log("configs"); !slices.Equal(got, []string{"check-configs --config-dir /etc/pullgate --files listener.toml,a.toml"}) {
				t.Errorf("the new pullgate got %q", got)
			}
			if tt.want != "" {
				in.checkFailed(r, 1, tt.want, before)
				return
			}
			if r.code != 0 || !strings.Contains(r.stdout, "@pullgate installed 0.2.0 ") {
				t.Fatalf("exit code %d\nstdout:\n%s\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}

			// An attestation that fails: no code of the release runs.
			in = newInstaller(t)
			in.release("0.2.0", says("pullgate 0.2.0"))
			in.installed([]byte(verifierPullgate))
			args[1], args[4] = in.gh, in.fromDir("0.2.0")
			cmd := in.command(args...)
			cmd.Env = append(cmd.Env, "FAKE_VERIFY_EXIT=1")
			before = files(t, in.bin)
			in.checkFailed(runCmd(t, cmd), 1, "refused", before)
			if got := in.log("pullgate-runs"); slices.Contains(got, "amd64") {
				t.Errorf("the new pullgate ran: %q", got)
			}
		})
	}
}
