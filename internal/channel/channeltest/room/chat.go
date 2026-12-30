//go:build linux

package room

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/state"
)

// Chat is the side of the people in the room Folder; it is a
// channeltest.Chat.
type Chat struct {
	T      *testing.T
	Folder string
	Key    string
	n      atomic.Int64
}

// Posts are the messages of the room, oldest first.
func (c *Chat) Posts() []Post {
	c.T.Helper()
	files, err := filepath.Glob(filepath.Join(c.Folder, "posts", "*.json"))
	if err != nil {
		c.T.Fatal(err)
	}
	slices.Sort(files)
	var out []Post
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // the room of the test
		if err != nil {
			c.T.Fatal(err)
		}
		var p Post
		if err := json.Unmarshal(b, &p); err != nil {
			c.T.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// Say writes one line into the room.
func (c *Chat) Say(s Said) {
	c.T.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		c.T.Fatal(err)
	}
	dir := filepath.Join(c.Folder, "said")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		c.T.Fatal(err)
	}
	if err := state.WriteFileAtomic(filepath.Join(dir, fmt.Sprintf("%020d-%06d.json", time.Now().UnixNano(), c.n.Add(1))), b, 0o600); err != nil {
		c.T.Fatal(err)
	}
}

// Question finds the open question that shows text.
func (c *Chat) Question(text string, actions []string) (string, bool) {
	for _, p := range c.Posts() {
		if strings.Contains(p.Text, text) && slices.Equal(p.Actions, actions) {
			return strconv.Itoa(p.ID), true
		}
	}
	return "", false
}

// Choose makes a choice on the post ref.
func (c *Chat) Choose(ref, action, approverID string) {
	n, _ := strconv.Atoi(ref)
	c.Say(Said{Key: c.Key, From: approverID, Post: n, Choose: action})
}

// Shows reports whether a post that is no question holds text.
func (c *Chat) Shows(text string) bool {
	return slices.ContainsFunc(c.Posts(), func(p Post) bool { return len(p.Actions) == 0 && strings.Contains(p.Text, text) })
}

// Handled is the number of lines that the channel took.
func (c *Chat) Handled() int {
	es, _ := os.ReadDir(filepath.Join(c.Folder, "taken"))
	return len(es)
}

// Command sends a command.
func (c *Chat) Command(approverID, command, instance string) {
	c.Say(Said{Key: c.Key, From: approverID, Command: command, Instance: instance})
}
