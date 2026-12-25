package bootstrap

import "golang.org/x/sys/unix"

// The requests that read and set the state of a terminal; their names
// differ between systems.
const (
	getTermios = unix.TCGETS
	setTermios = unix.TCSETS
)
