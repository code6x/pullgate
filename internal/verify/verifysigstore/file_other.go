//go:build !linux

package verifysigstore

import "errors"

// checkRootFile refuses: the checks of the owner and the mode are for
// Linux only, so verify-sigstore reads no trusted root elsewhere.
func checkRootFile(string) error {
	return errors.New("verify-sigstore runs on Linux only")
}
