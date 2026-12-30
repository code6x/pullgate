package tty

import "golang.org/x/sys/unix"

// The requests that read and set the state of a terminal; their names
// differ between systems.
const (
	getTermios = unix.TIOCGETA
	setTermios = unix.TIOCSETA
)
