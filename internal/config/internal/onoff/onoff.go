// Package onoff has the switch of the part of pullgate that is not
// finished: the config instance (DESIGN.md section 38). Only packages below
// internal/config can import it, so no other code can turn the switch.
package onoff

// ConfigInstance switches the config instance on. It is off in every
// release until the part is finished: then set it to true here, and remove
// the build tag and configtest. No config, environment variable, flag or
// commit reaches it.
//
// Two things turn it on, both only for tests: package configtest, in the
// process of a test, and the build tag pullgate_config_instance
// (internal/config/configinstance_tag.go), for the program that an
// end-to-end test builds.
var ConfigInstance = false
