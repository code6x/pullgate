package doctor

import (
	"path/filepath"

	"github.com/code6x/pullgate/internal/owned"
)

const ownedFix = " differs from what bootstrap recorded. Fix: find the tool that wrote it and restore the expected value, or run pullgate bootstrap again to rewrite it"

func (d *doc) checkOwnedFiles() {
	if d.o.Public {
		return
	}
	entries, err := owned.Load(d.o.StateDir, d.o.UID)
	if err != nil {
		d.problem("bootstrap baseline", err.Error())
		return
	}
	d.owned = entries
	if filepath.Clean(d.o.Listener) == filepath.Join(d.o.ConfigDir, "listener.toml") {
		d.checkOwnedFile("listener.toml", true)
	}
	d.checkOwnedFile("bot-token", true)
}

func (d *doc) checkOwnedFile(name string, critical bool) {
	want, ok := d.owned[name]
	if !ok {
		return
	}
	path := filepath.Join(d.o.ConfigDir, name)
	got, err := owned.FileHash(path, d.o.UID)
	if err == nil && got == want {
		return
	}
	if critical {
		d.problem("bootstrap drift", path+ownedFix+" (without --add)")
	} else {
		d.note("bootstrap drift", path+ownedFix)
	}
}
