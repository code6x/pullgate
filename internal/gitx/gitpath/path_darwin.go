package gitpath

// Path is where pullgate looks for git: MacPorts, the git installer for
// macOS, and Apple's command line tools. The first two come first: who
// installs one of them wants it, for example on an old macOS, whose tools
// have an old git. /usr/bin is not here: its git is only a stub that
// opens a dialog when the tools are missing. Homebrew is not here either:
// a user who is not root owns its files. Only tests change it.
var Path = "/opt/local/bin:/usr/local/git/bin:/Library/Developer/CommandLineTools/usr/bin"

// Tools is the PATH of a git command, for ssh and sh: only folders of
// macOS itself.
const Tools = "/usr/bin:/bin"
