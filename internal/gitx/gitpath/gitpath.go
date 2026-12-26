// Package gitpath holds the folders where pullgate finds git on Linux
// and macOS (DESIGN.md sections 6 and "macOS"). It is apart from gitx
// because testgit sets Path for a fake git, and the tests of gitx import
// testgit.
package gitpath
