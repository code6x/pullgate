package selfupdate

import "regexp"

// releaseNameRE is the name of a macOS archive of a release.
var releaseNameRE = regexp.MustCompile(`^pullgate_[0-9]+\.[0-9]+\.[0-9]+_darwin_(amd64|arm64)\.tar\.gz$`)

// releaseKind and releaseForm name the archives of releaseNameRE in an
// error.
const (
	releaseKind = "a macOS archive"
	releaseForm = "pullgate_X.Y.Z_darwin_ARCH.tar.gz"
)
