package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/gitx"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/state"
	"github.com/code6x/pullgate/internal/winsecure"
)

const reportReadFlags = int(windows.O_FILE_FLAG_OPEN_REPARSE_POINT)

// NewWindows builds a gate inside a root whose ancestors have been
// checked by the Windows entry point.
func NewWindows(cfg *config.Instance, root, git string, log *slog.Logger, out io.Writer) (*Env, error) {
	if err := winsecure.Check(root, true); err != nil {
		return nil, err
	}
	if cfg.Mode != config.ModeAsk && cfg.Mode != config.ModeOff {
		return nil, errors.New("mode requires approval on Windows. Fix: change the instance config")
	}
	for _, argv := range [][]string{cfg.Commands.Check, cfg.Commands.Summary, cfg.Commands.Apply, cfg.Commands.Health} {
		if len(argv) > 0 {
			if err := winsecure.CheckManaged(root, argv[0], false); err != nil {
				return nil, err
			}
		}
	}
	dir := state.Dir{Path: filepath.Join(root, "state", cfg.Name)}
	return &Env{
		Cfg: cfg, WindowsRoot: root, Dir: dir, Log: log, CmdOut: out,
		Spool: spool.Dirs{Base: filepath.Join(root, "spool"), Name: cfg.Name},
		Git:   &gitx.Git{Dir: dir.Repo(), Home: dir.Path, WindowsRoot: root, WindowsGit: git, Key: cfg.Repo.DeployKey, KnownHosts: cfg.Repo.KnownHosts, Folder: cfg.Repo.Dir},
	}, nil
}

// seeLog: the agent keeps no log on Windows.
const seeLog = "Fix: run pullgate doctor on the PC."

const listenerLog = "that the pullgate task runs"

// runLog: the agent keeps no log on Windows.
func runLog(string) string { return "Fix: run <code>pullgate doctor</code> on the PC." }

func (e *Env) takeAuto() (*spool.Approval, error) { return nil, nil }

func (e *Env) runApplyCommand(ctx context.Context, argv []string, c cmdEnv, out io.Writer) error {
	if err := winsecure.CheckManaged(e.WindowsRoot, argv[0], false); err != nil {
		return err
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return fmt.Errorf("find Windows PowerShell: %w. Fix: check the Windows installation", err)
	}
	// Every user can create files in the Temp folder of Windows, so the
	// script gets a new folder in it that only SYSTEM and Administrators
	// can use.
	temp, err := randomTemp(system, applyPrefix)
	if err != nil {
		return err
	}
	if err := winsecure.Mkdir(temp); err != nil {
		return err
	}
	defer e.removeTemp(temp)
	usual, err := usualEnv(system, temp)
	if err != nil {
		return err
	}
	prog, args := powerShell(system, argv)
	return runInJob(ctx, prog, args, append(e.environ(c), usual...), c.Tree, out, nil)
}

// usualEnv is what Windows itself and most programs need in their
// environment (DESIGN.md, "Windows"). Every value comes from Windows, none
// from the environment of the agent. PATHEXT is not optional: PowerShell
// sets a missing one to ".CPL", and then it runs no .exe at all.
func usualEnv(system, temp string) ([]string, error) {
	win := filepath.Dir(system)
	data, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return nil, fmt.Errorf("find the ProgramData folder: %w. Fix: check the Windows installation", err)
	}
	programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return nil, fmt.Errorf("find the Program Files folder: %w. Fix: check the Windows installation", err)
	}
	return []string{
		"ProgramData=" + data, "ProgramFiles=" + programs,
		"PATH=" + system + ";" + win + ";" + filepath.Join(system, "WindowsPowerShell", "v1.0"),
		"PATHEXT=.COM;.EXE;.BAT;.CMD", "ComSpec=" + filepath.Join(system, "cmd.exe"),
		"SystemRoot=" + win, "windir=" + win, "SystemDrive=" + filepath.VolumeName(win),
		"TEMP=" + temp, "TMP=" + temp,
	}, nil
}

// powerShell is Windows PowerShell with the script argv[0] and its
// arguments.
func powerShell(system string, argv []string) (string, []string) {
	return filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"),
		append([]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File"}, argv...)
}

func (e *Env) showRecipe(_ func(string, string)) {}

func (e *Env) noConfigInstance() error {
	return errors.New("a config instance ([config]) is not supported on Windows. Fix: remove [config] from " + e.Cfg.Path)
}

// writeConfigView: a config instance is not supported on Windows.
func (e *Env) writeConfigView(*trees, string) (string, string, error) {
	return "", "", e.noConfigInstance()
}

func (e *Env) configToken(string, string) string { return "" }

func (e *Env) sameConfig(string) error { return e.noConfigInstance() }

// changeOpen: there is no config instance on Windows.
func (e *Env) changeOpen() bool { return false }

// autoEnded: the agent of Windows reads the config once.
func (e *Env) autoEnded() bool { return false }

func (e *Env) undoConfig(_ context.Context, err error) error { return err }

// writeView: a manager instance is not supported on Windows.
func (e *Env) writeView(*trees, string) (string, error) {
	return "", errors.New("a manager instance ([instances]) is not supported on Windows. Fix: remove [instances] from " + e.Cfg.Path)
}

// DriftLine is the drift line of pullgate status: there is no drift
// report on Windows.
func (e *Env) DriftLine() string { return "" }
