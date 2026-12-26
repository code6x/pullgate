package main

import (
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/code6x/pullgate/internal/hostfolder"
)

// configCmd is "pullgate config check DIR" (DESIGN.md section 35): the
// checks of a folder that holds the config of a host. It only reads the
// folder, so any user can run it, for example in CI.
func configCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "check" || args[1] == "" || args[1][0] == '-' {
		return usageErr(stderr, "give pullgate config check DIR, the folder with listener.toml")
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
	files, err := hostfolder.ReadDir(args[1])
	if err != nil {
		say("PROBLEM  %v", err)
		return 1
	}
	f, errs := hostfolder.Parse(files, hostfolder.Options{})
	for _, e := range errs {
		say("PROBLEM  %v", e)
	}
	if len(errs) > 0 {
		say("%d problem(s) in %s. Nothing was changed.", len(errs), args[1])
		return 1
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
