//go:build !darwin

package gitpath

// Path is the PATH of every git command, and the only place where
// pullgate looks for git itself. The PATH of the pullgate process does not
// count: the shell of root may have another git than the units, and doctor
// must check the git that the units run. Only tests change it.
var Path = "/usr/local/bin:/usr/bin:/bin"

// Tools is the rest of the PATH of a git command: nothing, as Path has
// every folder.
const Tools = ""
