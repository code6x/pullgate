// Command macos-build helps to build pullgate for macOS on Intel. It is a
// tool of CI and of the release, and is not shipped (docs/releasing.md,
// "The macOS builds").
//
//	macos-build overlay DIR     write the overlay to DIR, print the path
//	                            for go build -overlay
//	macos-build symbols BINARY  check that macOS 10.15 has what it imports
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/code6x/pullgate/internal/macosbuild"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "macos-build:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 2 {
		switch args[0] {
		case "overlay":
			root, err := exec.CommandContext(context.Background(), "go", "env", "GOROOT").Output()
			if err != nil {
				return fmt.Errorf("go env GOROOT: %w", err)
			}
			p, err := macosbuild.Overlay(strings.TrimSpace(string(root)), args[1])
			if err != nil {
				return err
			}
			fmt.Println(p)
			return nil
		case "symbols":
			return macosbuild.Imports(args[1])
		}
	}
	return errors.New("give overlay DIR, or symbols BINARY")
}
