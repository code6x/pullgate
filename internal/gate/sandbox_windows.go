package gate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/winsecure"
)

// The folder and the limits of a check or summary on Windows.
const (
	sandboxPrefix    = "pullgate-check-" // of the folder of a run
	sandboxMemory    = 1 << 30
	sandboxProcesses = 256
)

// runSandboxed runs check or summary (DESIGN.md, "Windows", "check and
// summary"): under a virtual account that exists only for this run, with
// no privilege, no administrator group and low integrity, in a job with
// limits. The command gets read-only copies of the trees; it has no access
// to the folders of pullgate. It returns the output, and whether its end
// was lost.
func (e *Env) runSandboxed(parent context.Context, argv []string, c cmdEnv) (text string, cut bool, err error) {
	if err := winsecure.CheckManaged(e.WindowsRoot, argv[0], false); err != nil {
		return "", false, err
	}
	account, err := winsecure.NewAccount()
	if err != nil {
		return "", false, err
	}
	base := ""
	defer func() {
		// The account first: a process that still runs could keep a file.
		if cerr := account.Close(); cerr != nil {
			err = notEnded(cerr, err)
		}
		if base != "" {
			e.removeSandbox(base)
		}
	}()
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return "", false, fmt.Errorf("find Windows PowerShell: %w. Fix: check the Windows installation", err)
	}
	win := filepath.Dir(system)
	var r [16]byte
	if _, err := rand.Read(r[:]); err != nil {
		return "", false, err
	}
	dir := filepath.Join(win, "Temp", sandboxPrefix+hex.EncodeToString(r[:]))
	if err := account.MkdirFor(dir, false); err != nil {
		return "", false, err
	}
	base = dir
	in, script, work, err := sandboxFiles(account, base, argv[0], c)
	if err != nil {
		return "", false, fmt.Errorf("copy the files for the check: %w. Fix: check that the disk is not full", err)
	}
	data, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", false, err
	}
	programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", false, err
	}
	env := append(e.environ(in),
		"ProgramData="+data, "ProgramFiles="+programs,
		"PATH="+system+";"+win+";"+filepath.Join(system, "WindowsPowerShell", "v1.0"),
		"PSModulePath="+filepath.Join(system, "WindowsPowerShell", "v1.0", "Modules"),
		"PATHEXT=.COM;.EXE;.BAT;.CMD", "ComSpec="+filepath.Join(system, "cmd.exe"),
		"SystemRoot="+win, "windir="+win, "SystemDrive="+filepath.VolumeName(win),
		"TEMP="+work, "TMP="+work, "USERPROFILE="+work, "HOME="+work, "APPDATA="+work, "LOCALAPPDATA="+work)
	ctx, cancel := context.WithTimeout(parent, e.Cfg.Commands.CheckTimeout.Duration)
	defer cancel()
	out := &capBuf{}
	prog, args := powerShell(system, append([]string{script}, argv[1:]...))
	err = runInJob(ctx, prog, args, env, in.Tree, out, &sandbox{token: account.Token, memory: sandboxMemory, processes: sandboxProcesses, end: account.EndProcesses})
	if errors.Is(err, errOutputOpen) {
		return "", false, err // out is still written to
	}
	if err != nil && parent.Err() != nil {
		return "", false, fmt.Errorf("stopped: %w", parent.Err())
	}
	if ctx.Err() != nil && err != nil {
		err = fmt.Errorf("timed out after %s", e.Cfg.Commands.CheckTimeout.Duration)
	}
	// Windows ends a line with CR LF, and a message shows a CR as "?".
	text = strings.ReplaceAll(out.b.String(), "\r\n", "\n")
	// The owner sees the paths as NEW and OLD (shortTrees).
	text = strings.ReplaceAll(text, in.Tree, c.Tree)
	if in.OldTree != "" {
		text = strings.ReplaceAll(text, in.OldTree, c.OldTree)
	}
	return text, out.cut, err
}

// notEnded is the error of a run with processes that still run. It hides
// the exit status of the command: exit 3 must not make this run quiet.
func notEnded(cerr, err error) error {
	if err == nil {
		return cerr
	}
	return fmt.Errorf("%w (the command: %v)", cerr, err) //nolint:errorlint // hidden on purpose
}

// CleanSandboxes removes the folders of runs that a crash or a power cut
// left. The agent calls it at its start, before any run.
func CleanSandboxes(log *slog.Logger) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(system), "Temp", sandboxPrefix+"*"))
	for _, dir := range left {
		if err := winsecure.RemoveAll(dir); err != nil {
			log.Warn("the folder of a check stays. Fix: remove it as an administrator", "dir", dir, "err", err)
		}
	}
}

// removeSandbox removes the folder of a run. Windows can keep a file of a
// program for a moment after it ended.
func (e *Env) removeSandbox(base string) {
	var err error
	for range 20 {
		if err = winsecure.RemoveAll(base); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.Log.Warn("the folder of a check stays. Fix: remove it as an administrator", "dir", base, "err", err)
}

// sandboxFiles copies what a command may read into base, and makes its
// working folder. It returns the environment with the new paths, the
// script and the working folder.
func sandboxFiles(a *winsecure.Account, base, script string, c cmdEnv) (cmdEnv, string, string, error) {
	in := c
	in.Report, in.Instances = "", ""
	in.Tree = filepath.Join(base, "new")
	if err := copyTree(c.Tree, in.Tree); err != nil {
		return in, "", "", err
	}
	if c.OldTree != "" {
		in.OldTree = filepath.Join(base, "old")
		if err := copyTree(c.OldTree, in.OldTree); err != nil {
			return in, "", "", err
		}
	}
	if c.Changed != "" {
		in.Changed = filepath.Join(base, "changed")
		if err := copyFile(c.Changed, in.Changed); err != nil {
			return in, "", "", err
		}
	}
	dst := filepath.Join(base, "script", filepath.Base(script))
	if err := os.Mkdir(filepath.Dir(dst), 0o700); err != nil {
		return in, "", "", err
	}
	if err := copyFile(script, dst); err != nil {
		return in, "", "", err
	}
	work := filepath.Join(base, "work")
	return in, dst, work, a.MkdirFor(work, true)
}

// copyTree copies the exported tree src to the new folder dst. The files
// get the ACL of the folder above: the account can only read them. An
// exported tree has only folders and regular files.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.Mkdir(to, 0o700)
		case d.Type().IsRegular():
			return copyFile(p, to)
		}
		return errors.New("the exported tree has an entry that is not a file or a folder")
	})
}

func copyFile(src, dst string) error {
	r, err := os.Open(src) //nolint:gosec // a file that pullgate exported or checked, in its protected folder
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	w, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a new file in the new folder of this run
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	return errors.Join(err, w.Close())
}
