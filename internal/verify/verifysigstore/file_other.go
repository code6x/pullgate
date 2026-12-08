//go:build !linux

package verifysigstore

import "errors"

// oNoFollow is not used elsewhere: checkRootFile refuses first.
const oNoFollow = 0

// checkRootFile refuses: the checks of the owner and the mode are for
// Linux only, so verify-sigstore reads no trusted root elsewhere.
func checkRootFile(string) error {
	return errors.New("verify-sigstore runs on Linux only")
}
