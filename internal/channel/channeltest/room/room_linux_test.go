package room

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/code6x/pullgate/internal/channel/channeltest"
	"github.com/code6x/pullgate/internal/testgit"
)

// The test binary is the plugin: "plugin channel-room OP".
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "plugin" && os.Args[2] == "channel-room" {
		os.Exit(Serve(context.Background(), os.Args[3], os.Stdin, os.Stdout, os.Stderr)) //nolint:forbidigo // the test binary is the plugin
	}
	os.Exit(m.Run())
}

const (
	owner = "@owner:chat.example.com"
	key   = "room-key-made-by-the-test"
)

// TestConformance: a channel that is not channel-telegram passes the same
// suite (DESIGN.md section 30).
func TestConformance(t *testing.T) {
	dir := testgit.PrivateDir(t)
	secret := filepath.Join(dir, "room-key")
	if err := os.WriteFile(secret, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := &Chat{T: t, Folder: filepath.Join(dir, "room"), Key: key}
	channeltest.Run(t, channeltest.Harness{
		ID: ID, Program: self, Args: []string{"plugin", "channel-room"}, Version: Version,
		Settings: map[string]any{"folder": c.Folder}, SecretFile: secret, Chat: c,
		Approver: owner, Helper: "@helper:chat.example.com", Stranger: "@stranger:chat.example.com",
		Refused: map[string]func(ref, approverID string){
			"a line without the key": func(ref, id string) {
				n, _ := strconv.Atoi(ref)
				c.Say(Said{Key: "another key", From: id, Post: n, Choose: "apply"})
			},
			"another post": func(ref, id string) {
				n, _ := strconv.Atoi(ref)
				c.Say(Said{Key: key, From: id, Post: n + 1000, Choose: "apply"})
			},
			"another choice": func(ref, id string) { c.Choose(ref, "reapply", id) },
		},
	})
}
