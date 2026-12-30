package bootstrap

import (
	"os"

	"github.com/code6x/pullgate/internal/tty"
)

// terminal is stdin when it is a terminal, else nil.
func (o *Options) terminal() *os.File {
	f, ok := o.Stdin.(*os.File)
	if !ok || f == nil || !tty.Is(f) {
		return nil
	}
	return f
}

// hideInput turns off the echo of the terminal f (tty.HideInput).
func hideInput(f *os.File) (func(), error) { return tty.HideInput(f) }
