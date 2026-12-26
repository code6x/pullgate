//go:build unix && !linux

package gate

// hostConfigMain: a config instance works only on Linux.
func hostConfigMain([]string) int { return 64 }
