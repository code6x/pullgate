package verifygh

import (
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/winsecure"
)

// DefaultGH is the path of gh when the settings name none: GitHub CLI
// for all users in Program Files, found with the known folder API.
var DefaultGH = defaultGH()

func defaultGH() string {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		// A path that never passes checkGHFile: fail closed.
		return `C:\Program Files\GitHub CLI\gh.exe`
	}
	return filepath.Join(dir, "GitHub CLI", "gh.exe")
}

// checkGHFile checks gh as other managed files on Windows (DESIGN.md,
// "Windows"): owned by SYSTEM or Administrators (or TrustedInstaller),
// and only those can change it or a folder above it.
func checkGHFile(gh string) error {
	return winsecure.CheckSystemPath(gh, false)
}

// ghEnv is the environment of gh, with home as its home and temporary
// folder. gh needs SystemRoot to start on Windows.
func ghEnv(home string) []string {
	sys, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		sys = `C:\Windows`
	}
	return []string{"SystemRoot=" + sys, "PATH=" + filepath.Join(sys, "System32"), "USERPROFILE=" + home, "HOME=" + home,
		"APPDATA=" + home, "LOCALAPPDATA=" + home, "TEMP=" + home, "TMP=" + home}
}

// setGroup does nothing on Windows: at the time limit, gh itself is
// killed (exec.CommandContext), and WaitDelay stops the wait for pipes
// that a child of gh may hold open.
func setGroup(*exec.Cmd, bool) {}
