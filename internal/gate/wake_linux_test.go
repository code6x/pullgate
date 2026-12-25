package gate

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/spool"
	"github.com/code6x/pullgate/internal/testgit"
)

// TestWake: channel-wake starts the apply unit for a decision, the run
// unit for a request, and the update unit for the updates, of a channel
// after the first; nothing for the first channel (its path units watch
// it), and nothing with one channel.
func TestWake(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := testgit.PrivateDir(t)
	etc, sp := filepath.Join(dir, "etc"), filepath.Join(dir, "spool")
	for _, d := range []string{etc, sp} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	listener := func(two bool) {
		body := fmt.Sprintf("instances = [\"app\", \"web\"]\nspool_dir = %q\n\n[[channel]]\nname = \"telegram\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { chat_id = 42 }\n", sp)
		if two {
			body += "\n[[channel]]\nname = \"tg2\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { chat_id = 43 }\n"
		}
		body += fmt.Sprintf("\n[[approver]]\nname = \"owner\"\nchannel = \"telegram\"\nid = \"111\"\n\n[updates]\nlistener_user = %q\n", u.Username)
		if err := os.WriteFile(filepath.Join(etc, "listener.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	own := spool.Owners{ListenerUID: os.Geteuid(), ListenerGID: os.Getegid()}
	uid := uint32(os.Geteuid())
	second := config.ChannelSpool(sp, 1)
	for _, d := range []spool.Dirs{{Base: sp, Name: "app"}, {Base: second, Name: "app"}, {Base: second, Name: "web"}, {Base: second, Name: spool.SelfName}, {Base: second, Name: spool.RebootName}, {Base: second, Name: spool.AddName}} {
		if err := d.Ensure(uid, own); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var started []string
	start := func(unit string) error { started = append(started, unit); return nil }
	listener(true)
	if err := Wake(etc, sp, uid, start, log); err != nil || len(started) != 0 {
		t.Fatalf("empty spools start nothing: %v %v", started, err)
	}
	// The first channel's files: its own path units start them.
	if err := (spool.Dirs{Base: sp, Name: "app"}).WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	if err := (spool.Dirs{Base: second, Name: "app"}).WriteApproval(spool.Approval{QuestionID: "x", Action: "apply", Approver: "111"}); err != nil {
		t.Fatal(err)
	}
	if err := (spool.Dirs{Base: second, Name: "web"}).WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	if err := (spool.Dirs{Base: second, Name: spool.SelfName}).WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	if err := (spool.Dirs{Base: second, Name: spool.RebootName}).WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	if err := (spool.Dirs{Base: second, Name: spool.AddName}).WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	if err := Wake(etc, sp, uid, start, log); err != nil {
		t.Fatal(err)
	}
	want := []string{"pullgate-add.service", "pullgate-apply@app.service", "pullgate-reboot.service", "pullgate-run@web.service", "pullgate-update.service"}
	if !slices.Equal(started, want) {
		t.Fatalf("started %v, want %v", started, want)
	}
	started = nil
	listener(false)
	if err := Wake(etc, sp, uid, start, log); err != nil || len(started) != 0 {
		t.Fatalf("one channel: nothing to wake: %v %v", started, err)
	}
	listener(true)
	if err := Wake(etc, sp, uid, func(string) error { return fmt.Errorf("refused") }, log); err == nil {
		t.Fatal("a unit that does not start is an error")
	}

	// Deny paths. Empty the spools first.
	for _, d := range []spool.Dirs{{Base: second, Name: "app"}, {Base: second, Name: "web"}, {Base: second, Name: spool.SelfName}, {Base: second, Name: spool.RebootName}, {Base: second, Name: spool.AddName}} {
		for _, sub := range []string{d.Inbox(), d.CheckDir()} {
			ents, err := os.ReadDir(sub)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range ents {
				if err := os.Remove(filepath.Join(sub, e.Name())); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	started = nil
	// A file that is being written (a dot name) wakes nothing.
	if err := os.WriteFile(filepath.Join((spool.Dirs{Base: second, Name: "app"}).Inbox(), ".tmp-x"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A spool of an instance that is not in the config wakes nothing.
	stray := spool.Dirs{Base: second, Name: "stray"}
	if err := stray.Ensure(uid, own); err != nil {
		t.Fatal(err)
	}
	if err := stray.WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	if err := Wake(etc, sp, uid, start, log); err != nil || len(started) != 0 {
		t.Fatalf("a dot name or an unknown instance wakes nothing: %v %v", started, err)
	}
	// A third channel whose place does not exist yet: no error, nothing.
	body, err := os.ReadFile(filepath.Join(etc, "listener.toml"))
	if err != nil {
		t.Fatal(err)
	}
	three := strings.Replace(string(body), "\n[[approver]]", "\n[[channel]]\nname = \"tg3\"\nplugin = \"code6x.pullgate/channel-telegram\"\nsettings = { chat_id = 44 }\n\n[[approver]]", 1)
	if three == string(body) {
		t.Fatal("the test did not add a third channel")
	}
	if err := os.WriteFile(filepath.Join(etc, "listener.toml"), []byte(three), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Wake(etc, sp, uid, start, log); err != nil || len(started) != 0 {
		t.Fatalf("a place that does not exist wakes nothing: %v %v", started, err)
	}
	// A listener.toml that others can write: an error, and no start,
	// even with a request waiting.
	if err := (spool.Dirs{Base: second, Name: "web"}).WriteCheck("111"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(etc, "listener.toml"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := Wake(etc, sp, uid, start, log); err == nil || len(started) != 0 {
		t.Fatalf("a listener.toml that others can write: want an error and no start, got %v %v", started, err)
	}
}
