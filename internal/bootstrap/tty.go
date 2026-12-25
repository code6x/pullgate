package bootstrap

import (
	"os"

	"golang.org/x/sys/unix"
)

// terminal is stdin when it is a terminal, else nil.
func (o *Options) terminal() *os.File {
	f, ok := o.Stdin.(*os.File)
	if !ok || f == nil {
		return nil
	}
	if _, err := unix.IoctlGetTermios(int(f.Fd()), getTermios); err != nil {
		return nil
	}
	return f
}

// hideInput turns off the echo of the terminal f, and returns a func that
// sets the terminal back as it was. systemd-ask-password turns the echo
// off only on its controlling terminal: without one (su -c, setsid) the
// token would show. And when it is killed (Ctrl-C), it leaves it off.
func hideInput(f *os.File) (func(), error) {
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
