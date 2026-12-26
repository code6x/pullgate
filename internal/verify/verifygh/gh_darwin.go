package verifygh

import (
	"context"
	"errors"
)

// DefaultGH: macOS has no gh in a folder of root, so there is no default.
// install-macos.sh gives the pinned one.
const DefaultGH = ""

func defaultGH(context.Context) (string, error) {
	return "", errors.New("no gh is given. Fix: run install-macos.sh, which gets the pinned gh, or give --gh PATH with a gh that only root can change")
}

// checkKept: pullgate keeps no gh on macOS.
func checkKept(string) error { return nil }
