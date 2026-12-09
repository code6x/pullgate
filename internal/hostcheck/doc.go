// Package hostcheck is the host check (DESIGN.md section 32): one check
// of the whole host, set by root in the [host_check] table of
// listener.toml. It runs after every apply and rollback of any instance,
// once after a boot, and on a timer. It sends a notice only when its
// text changes, and pings an optional heartbeat URL (a dead-man's
// switch) after a good run while the listener is alive.
//
// It only reports: it never changes the result of an apply, and it never
// rolls back or holds anything. That is the job of each instance's
// health command.
package hostcheck
