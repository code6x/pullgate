//go:build unix && !darwin

package safedir

// checkMore: on Linux, the mode shows it when an ACL gives others the
// right to write.
func checkMore(string) error { return nil }
