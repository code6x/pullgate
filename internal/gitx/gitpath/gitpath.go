// Package gitpath holds the folders where pullgate finds git on Linux
// (DESIGN.md section 6). It is apart from gitx because testgit sets Path
// for a fake git, and the tests of gitx import testgit.
package gitpath

// Path is the PATH of every git command, and the only place where
// pullgate looks for git itself. The PATH of the pullgate process does not
// count: the shell of root may have another git than the units, and doctor
// must check the git that the units run. Only tests change it.
var Path = "/usr/local/bin:/usr/bin:/bin"
