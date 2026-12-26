package selfupdate

import "regexp"

// releaseNameRE is the name of a Linux tarball of a release.
var releaseNameRE = regexp.MustCompile(`^pullgate_[0-9]+\.[0-9]+\.[0-9]+_linux_(amd64|arm64)\.tar\.gz$`)

// releaseKind and releaseForm name the archives of releaseNameRE in an
// error.
const (
	releaseKind = "a Linux tarball"
	releaseForm = "pullgate_X.Y.Z_linux_ARCH.tar.gz"
)
