// Package reboot is "pullgate reboot": /reboot with a tap, and the "Up
// again" message after the boot (DESIGN.md section 33). Root runs it from
// pullgate-reboot.service. The listener only writes a request file with
// fixed content, or a tap; root decides, takes the lock of every instance,
// writes a marker with the boot ID, and runs the reboot command of
// listener.toml. After the boot it sees the marker with an old boot ID
// and sends one message.
package reboot
