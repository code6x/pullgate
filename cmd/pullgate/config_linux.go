package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"github.com/code6x/pullgate/internal/hostfolder"
)

// configCmd is "pullgate config check DIR" (DESIGN.md section 35), the
// checks of a folder that holds the config of a host, and "pullgate config
// diff OLD NEW" (section 37), each key that differs between two of them.
// It only reads the folders, so any user can run it, for example in CI.
func configCmd(args []string, stdout, stderr io.Writer) int {
	// A list that is cut off must not look like a good one.
	w := &checkedWriter{w: stdout}
	code := configRun(args, w, stderr)
	if w.err != nil {
		_, _ = fmt.Fprintf(stderr, "pullgate: the output could not be written: %v. It is not whole. Fix: look at where the output goes, then run this again\n", w.err)
		return 1
	}
	return code
}

// checkedWriter keeps the first error of a write.
type checkedWriter struct {
	w   io.Writer
	err error
}

func (c *checkedWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if c.err == nil {
		c.err = err
	}
	return n, err
}

func configRun(args []string, stdout, stderr io.Writer) int {
	dirs := 0
	if len(args) > 0 {
		dirs = map[string]int{"check": 1, "diff": 2}[args[0]]
	}
	if dirs == 0 || len(args) != 1+dirs || slices.ContainsFunc(args[1:], func(a string) bool { return a == "" || a[0] == '-' }) {
		return usageErr(stderr, "give pullgate config check DIR, the folder with listener.toml, or pullgate config diff OLD NEW, two such folders")
	}
	// A name or a value of the folder must not write its own lines or
	// terminal codes.
	say := func(format string, a ...any) {
		_, _ = fmt.Fprintln(stdout, strings.Map(func(r rune) rune {
			if unicode.IsPrint(r) {
				return r
			}
			return '?'
		}, fmt.Sprintf(format, a...)))
	}
	load := func(dir string) *hostfolder.Folder {
		files, err := hostfolder.ReadDir(dir)
		if err != nil {
			say("PROBLEM  %v", err)
			return nil
		}
		f, errs := hostfolder.Parse(files, hostfolder.Options{})
		for _, e := range errs {
			say("PROBLEM  %v", e)
		}
		if len(errs) > 0 {
			say("%d problem(s) in %s. Nothing was changed.", len(errs), dir)
			return nil
		}
		return f
	}
	f := load(args[1])
	if f == nil {
		return 1
	}
	if args[0] == "diff" {
		after := load(args[2])
		if after == nil {
			return 1
		}
		changes, err := hostfolder.Diff(f, after, hostfolder.Options{})
		if err != nil {
			say("PROBLEM  %v", err)
			return 1
		}
		gate := 0
		for _, c := range changes {
			if c.Gate {
				gate++
			}
			say("%s", c.Line())
		}
		say("%d change(s), %d of them of the gate.", len(changes), gate)
		return 0
	}
	say("ok       %s: %d channel(s), %d approver(s)", hostfolder.ListenerFile, len(f.Listener.Channels), len(f.Listener.Approvers))
	for _, in := range f.Instances {
		from := "no recipe: its programs must be on the host"
		if in.Recipe != nil {
			from = "recipe " + in.Recipe.Src.Slug() + " " + in.Recipe.Src.Tag()
		}
		say("ok       %s.toml: mode %s, %s", in.Name, in.Config.Mode, from)
	}
	for _, n := range f.Notes {
		say("note     %s", n)
	}
	say("The folder %s is good. Nothing was changed.", args[1])
	return 0
}
