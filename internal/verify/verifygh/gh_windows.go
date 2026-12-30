package verifygh

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/code6x/pullgate/internal/winsecure"
)

// DefaultGH is the path of gh when the settings name none: GitHub CLI
// for all users in Program Files, found with the known folder API.
var DefaultGH = programFilesGH()

// checkKept: Windows keeps no pinned gh.
func checkKept(string) error { return nil }

// defaultGH is the gh when the settings name none: DefaultGH. Windows
// keeps no pinned gh.
func defaultGH(context.Context) (string, error) { return DefaultGH, nil }

func programFilesGH() string {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		// The usual path; checkGHFile still checks it.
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

// makeHome makes the empty home of one run of gh: a new folder with a
// random name in the Temp folder of Windows, made with a protected ACL
// (only SYSTEM and Administrators). Users may add folders to that Temp
// folder but cannot delete or rename what others made, so no other user
// can put a config or a trusted root of Sigstore into gh's home, before
// or during the run. The Temp folder of a user is not used: the user's
// own programs that run without elevation could change it.
func makeHome() (string, error) {
	sys, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return "", err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	home := filepath.Join(sys, "Temp", "pullgate-gh-"+hex.EncodeToString(b[:]))
	if err := winsecure.Mkdir(home); err != nil {
		return "", err
	}
	return home, nil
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
// that a child of gh may hold open. gh runs in no Job Object of its own,
// so a child that gh started would keep running (DESIGN.md, "Windows").
func setGroup(*exec.Cmd, bool) {}
