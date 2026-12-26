//go:build unix

// Package tty reads a secret from a terminal without echo.
package tty

import (
	"os"

	"golang.org/x/sys/unix"
)

// Is reports whether f is a terminal.
func Is(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), getTermios)
	return err == nil
}

// HideInput turns off the echo of the terminal f, and returns a func that
// sets the terminal back as it was. systemd-ask-password turns the echo
// off only on its controlling terminal: without one (su -c, setsid) the
// token would show. And when it is killed (Ctrl-C), it leaves it off.
func HideInput(f *os.File) (func(), error) {
	st, err := unix.IoctlGetTermios(int(f.Fd()), getTermios)
	if err != nil {
		return nil, err
	}
	hidden := *st
	hidden.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(int(f.Fd()), setTermios, &hidden); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(int(f.Fd()), setTermios, st) }, nil
}
