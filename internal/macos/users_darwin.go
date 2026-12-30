package macos

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"os/user"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var userRE = regexp.MustCompile(`^_[a-z][a-z0-9]{0,29}$`)

func dscl(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/dscl", append([]string{"."}, args...)...) //nolint:gosec // the program of macOS, with checked names
	cmd.Env = []string{"PATH=" + systemPath}
	cmd.Dir = "/"
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("dscl %s: %w: %.300s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// The range of the IDs of system users that Apple leaves to others. The
// login window does not show a user below 500.
const minID, maxID = 300, 399

// EnsureUser makes the system user name with a group of its own, the same
// name and ID, no password, no shell and no home, when there is none. A
// user that is there must not be root and must have that group.
func EnsureUser(ctx context.Context, name string) error {
	if !userRE.MatchString(name) {
		return fmt.Errorf("%q is not the name of a system user of macOS", name)
	}
	// Only a sure "no" counts: a new record would change the one there.
	var noUser user.UnknownUserError
	switch _, err := user.Lookup(name); {
	case err == nil:
		return checkUser(name)
	case !errors.As(err, &noUser):
		return fmt.Errorf("look up the user %s: %w. Fix: try again", name, err)
	}
	for _, l := range []string{"/Users", "/Groups"} {
		out, err := dscl(ctx, "-list", l)
		if err != nil {
			return err
		}
		if slices.Contains(strings.Fields(out), name) {
			return fmt.Errorf("there is a half-made user or group %s already. Fix: remove it (sudo dscl . -delete %s/%s), then run this again", name, l, name)
		}
	}
	id, err := freeID(ctx)
	if err != nil {
		return err
	}
	n := strconv.Itoa(id)
	group, person := "/Groups/"+name, "/Users/"+name
	for _, a := range [][]string{
		{group}, {group, "PrimaryGroupID", n}, {group, "RealName", "pullgate"}, {group, "Password", "*"},
		{person}, {person, "UniqueID", n}, {person, "PrimaryGroupID", n}, {person, "RealName", "pullgate"},
		{person, "Password", "*"}, {person, "UserShell", "/usr/bin/false"}, {person, "NFSHomeDirectory", "/var/empty"}, {person, "IsHidden", "1"},
	} {
		if _, err := dscl(ctx, append([]string{"-create"}, a...)...); err != nil {
			// No half-made user stays: the next try would take it.
			_, _ = dscl(context.WithoutCancel(ctx), "-delete", person)
			_, _ = dscl(context.WithoutCancel(ctx), "-delete", group)
			return fmt.Errorf("make the user %s: %w. Fix: run it as root (sudo)", name, err)
		}
	}
	// macOS can remember for a moment that there is no such user.
	flush := exec.CommandContext(ctx, "/usr/bin/dscacheutil", "-flushcache")
	_ = flush.Run()
	for range 20 {
		if err = checkUser(name); err == nil || !sleep(ctx, 500*time.Millisecond) {
			return err
		}
	}
	return err
}

func checkUser(name string) error {
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	g, err := user.LookupGroupId(u.Gid)
	if err != nil {
		return err
	}
	if u.Uid == "0" || u.Gid == "0" || g.Name != name {
		return fmt.Errorf("the user %s is there, but it is root or does not have the group %s of its own. Fix: remove that user, then run this again", name, name)
	}
	return nil
}

// freeID is an ID that no user and no group has.
func freeID(ctx context.Context) (int, error) {
	used := map[int]bool{}
	for _, l := range [][2]string{{"/Users", "UniqueID"}, {"/Users", "PrimaryGroupID"}, {"/Groups", "PrimaryGroupID"}} {
		out, err := dscl(ctx, "-list", l[0], l[1])
		if err != nil {
			return 0, err
		}
		for line := range strings.Lines(out) {
			if f := strings.Fields(line); len(f) > 1 {
				if n, err := strconv.Atoi(f[len(f)-1]); err == nil {
					used[n] = true
				}
			}
		}
	}
	for id := maxID; id >= minID; id-- {
		if !used[id] {
			return id, nil
		}
	}
	return 0, errors.New("no free user ID from 300 to 399")
}
