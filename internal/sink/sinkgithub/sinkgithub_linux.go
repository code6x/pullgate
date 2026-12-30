//go:build linux

package sinkgithub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/safedir"
	"github.com/code6x/pullgate/internal/sink"
)

// CheckRootSecret is the check of a token file that root reads (the old
// [github] block, DESIGN.md section 22): owned by uid (root), mode 0600,
// not a link, and in folders that only root can write, as before.
func CheckRootSecret(path string, uid uint32) error {
	if path == "" || !filepath.IsAbs(path) {
		return errors.New("the token file must be an absolute path. Fix: set secret_file (token_file of [github]) to a path like /etc/pullgate/NAME.github-token")
	}
	if err := safedir.CheckParents(filepath.Dir(path), uid); err != nil {
		return fmt.Errorf("the token file %s: %w. Fix: keep it in a folder that only root can write, like /etc/pullgate", path, err)
	}
	if err := safedir.CheckFile(path, uid, true); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("the token file %s is missing. Fix: write the token there, owned by root, mode 0600", path)
		}
		return fmt.Errorf("the token file: %w", err)
	}
	return nil
}

// Impl is sink-github.
type Impl struct {
	HTTP *http.Client // nil is NewHTTPClient(nil)
}

var _ sink.Impl = (*Impl)(nil)

// Describe answers describe.
func (i *Impl) Describe() plugin.Description {
	return plugin.Description{
		ID: ID, Version: Version, Contract: sink.Type, ContractVersion: sink.ContractVersion,
		Operations: []string{plugin.Describe, sink.OpPublish, sink.OpCheck, sink.OpPromotion}, Can: []string{sink.CanDeployment, sink.CanPromotion},
	}
}

func (i *Impl) client(raw json.RawMessage, secret string) (*Client, error) {
	s, err := parseSettings(raw)
	if err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		if err := CheckRootSecret(secret, 0); err != nil {
			return nil, err
		}
	}
	tok, err := sink.ReadSecret(secret)
	if err != nil {
		return nil, err
	}
	return &Client{S: s, Token: tok, HTTP: i.HTTP}, nil
}

// Publish posts what the event needs (publish), with the token of the
// secret file.
func (i *Impl) Publish(ctx context.Context, in sink.PublishIn) sink.PublishOut {
	return publish(ctx, in, i.client)
}

// Check reads the repo and one deployment (check), with the token of the
// secret file.
func (i *Impl) Check(ctx context.Context, in sink.CheckIn) sink.CheckOut {
	return check(ctx, in, i.client)
}
