package config

import (
	"errors"
	"fmt"
	"math"
	"strconv"
)

// ErrID is the number of an account that pullgate does not take. FixID says
// how to fix it: the account is there, so "make the user" would be wrong.
var ErrID = errors.New("not a user or group ID that pullgate takes")

// FixID is the fix for ErrID.
const FixID = "Fix: give the account another ID, from 1 to 4294967294"

// ParseID reads the number of a user or a group, as the user database
// gives it. The kernel takes 32 bits, so a bigger number would become
// another ID: 4294967296 is 0, root. 4294967295 is no ID: chown takes it as
// "leave the owner as it is".
func ParseID(s string) (int, error) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n == math.MaxUint32 || n > math.MaxInt { // MaxInt: a 32-bit system
		return 0, fmt.Errorf("%w: %q", ErrID, s)
	}
	return int(n), nil
}
