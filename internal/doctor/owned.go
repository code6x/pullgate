package doctor

import (
	"path/filepath"
	"slices"

	"github.com/code6x/pullgate/internal/owned"
)

const ownedFix = " differs from what bootstrap recorded. Fix: find the tool that wrote it and restore the expected value"

// The second half of each fix: what bootstrap does to rewrite the file.
const (
	fixListener = ". If you made this edit yourself, run pullgate listener accept as root in a terminal. Or pair again: run pullgate bootstrap without --add"
	fixPair     = ", or pair again: run pullgate bootstrap without --add"
	fixKey      = ", or remove the key and its .pub, run pullgate bootstrap again and give the new public key to the Git host"
	fixHosts    = ", or run pullgate bootstrap again to rewrite it"
	fixMode     = ", or set mode = \"ask\" again"
)

func (d *doc) checkOwnedFiles() {
	if d.o.Public {
		return
	}
	entries, err := d.o.Baseline, error(nil)
	if entries == nil {
		entries, err = owned.Load(d.o.StateDir, d.o.UID)
	}
	if err != nil {
		d.problem("bootstrap baseline", err.Error())
		return
	}
	d.owned = entries
	if filepath.Clean(d.o.Listener) == filepath.Join(d.o.ConfigDir, "listener.toml") {
		d.checkOwnedFile("listener.toml", true, fixListener)
	}
	d.checkOwnedFile("bot-token", true, fixPair)
}

func (d *doc) checkOwnedFile(name string, critical bool, fix string) {
	want, ok := d.owned[name]
	if !ok {
		return
	}
	path := filepath.Join(d.o.ConfigDir, name)
	hashes := func(p string, uid uint32) ([]string, error) {
		h, err := owned.FileHash(p, uid)
		return []string{h}, err
	}
	if name == "listener.toml" {
		hashes = owned.ListenerFileHashes
	}
	got, err := hashes(path, d.o.UID)
	if err == nil && slices.Contains(got, want) {
		return
	}
	if critical {
		d.problem("bootstrap drift", path+ownedFix+fix)
	} else {
		d.note("bootstrap drift", path+ownedFix+fix)
	}
}
