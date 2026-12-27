// Package configtest switches on, in the process of a test, what a release
// has switched off. Only tests import it.
package configtest

import (
	"testing"

	"github.com/code6x/pullgate/internal/config/internal/onoff"
)

// ConfigInstance switches the config instance on (DESIGN.md section 38),
// until the function that it returns is called. It is for tests that run
// one after the other: the switch is for the whole process.
func ConfigInstance() (off func()) {
	if !testing.Testing() {
		panic("the config instance is only for tests")
	}
	was := onoff.ConfigInstance
	onoff.ConfigInstance = true
	return func() { onoff.ConfigInstance = was }
}
