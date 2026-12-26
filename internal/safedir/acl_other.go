//go:build unix && !darwin

package safedir

// CheckMore checks nothing: on Linux, the mode shows it when an ACL
// gives others the right to write.
func CheckMore(string) error { return nil }
