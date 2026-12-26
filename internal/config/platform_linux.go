package config

import (
	"os"
	"path/filepath"
)

// DefaultListenerUser is the [listener] user when the config sets none,
// and DefaultCheckUser the [commands] check_user.
const (
	DefaultListenerUser = "pullgate"
	DefaultCheckUser    = "pullgate-check"
)

func validateKeys(*Instance) error         { return nil }
func validateListenerKeys(*Listener) error { return nil }

func listenerDefaults(c *Listener) {
	if c.SpoolDir == "" {
		c.SpoolDir = "/var/spool/pullgate"
	}
	if c.StateFile == "" {
		c.StateFile = "/var/lib/pullgate-listener/state.json"
	}
	if c.APIURL == "" {
		c.APIURL = "https://api.telegram.org"
	}
	if c.TokenFile == "" {
		if d := os.Getenv("CREDENTIALS_DIRECTORY"); d != "" {
			c.TokenFile = filepath.Join(d, "bot-token")
		}
	}
}
