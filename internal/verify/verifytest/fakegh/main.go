// Command fakegh is a fake gh for the tests on Windows, where a shell
// script cannot be the gh. It never checks anything:
//
//   - "gh --version" prints "gh version V (2026-01-01)", where V is the
//     content of the file "version" next to the program (default 2.102.0).
//   - Any other call writes its arguments, one a line, to "args" and its
//     environment to "env" next to the program, and prints the file of
//     --bundle: the fake bundle is the JSON output of gh. A bundle that
//     starts with the line BROKEN is a bad signature: it prints the rest
//     and exits with 1.
package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		fail("cannot find the program: " + err.Error())
	}
	dir := filepath.Dir(exe)
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "--version" {
		v := "2.102.0"
		if b, err := os.ReadFile(filepath.Join(dir, "version")); err == nil {
			v = strings.TrimSpace(string(b))
		}
		fmt.Printf("gh version %s (2026-01-01)\nhttps://github.com/cli/cli/releases/tag/v%s\n", v, v)
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "args"), []byte(strings.Join(args, "\n")+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "env"), []byte(strings.Join(os.Environ(), "\n")+"\n"), 0o600)
	var bundle string
	for i, a := range args {
		if a == "--bundle" && i+1 < len(args) {
			bundle = args[i+1]
		}
	}
	b, err := os.ReadFile(bundle)
	if err != nil {
		fail("no bundle")
	}
	if rest, ok := bytes.CutPrefix(b, []byte("BROKEN\n")); ok {
		_, _ = os.Stdout.Write(rest)
		fail("signature does not verify")
	}
	_, _ = os.Stdout.Write(b)
}

func fail(msg string) {
	_, _ = fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
