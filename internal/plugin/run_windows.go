package plugin

import (
	"context"
	"errors"
	"io"
	"os"
)

func openNoFollow(p string) (*os.File, error) { return os.Open(p) } //nolint:gosec // a checked plugin file

func run(context.Context, []string, []string, Cred, io.Reader, io.Writer, io.Writer) error {
	return errors.New("plugins are not supported on Windows yet. Fix: remove the plugins from the instance config")
}

func checkOpen(*os.File, uint32) error {
	return errors.New("plugins are not supported on Windows yet")
}
