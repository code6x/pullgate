//go:build unix

package gitx

import "syscall"

const syscallNoFollow = syscall.O_NOFOLLOW
