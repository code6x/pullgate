//go:build pullgate_config_instance

package config

import "github.com/code6x/pullgate/internal/config/internal/onoff"

// Only an end-to-end test builds pullgate with this tag, never a release.
func init() { onoff.ConfigInstance = true }
