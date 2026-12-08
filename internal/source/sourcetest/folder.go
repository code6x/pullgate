package sourcetest

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source"
)

// FolderID is the ID of the test source Folder.
const FolderID = "example.tools/source-folder"

// FolderImpl is a second source, for tests: a plain folder on a web
// server. The files of the release X.Y.Z are BASE/PROJECT/X.Y.Z/NAME;
// BASE/PROJECT/X.Y.Z/SHA256SUMS lists every file of the release, and
// BASE/PROJECT/latest holds the newest X.Y.Z. It has no stable ID. It
// shows that the contract does not need a forge.
type FolderImpl struct {
	Client *http.Client
}

var _ source.Impl = (*FolderImpl)(nil)

// Describe answers describe.
func (f *FolderImpl) Describe() plugin.Description {
	return plugin.Description{
		ID: FolderID, Version: "1.0.0", Contract: source.Type, ContractVersion: source.ContractVersion,
		Operations: []string{plugin.Describe, source.OpLookup, source.OpResolve, source.OpFetch},
		Can:        []string{source.CanLatest},
	}
}

func (f *FolderImpl) get(ctx context.Context, url string, max int64) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	c := f.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %s", url, plugin.CleanReason(err.Error()))
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength > max {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return resp.Body, nil
}

func (f *FolderImpl) small(ctx context.Context, url string) ([]byte, error) {
	r, err := f.get(ctx, url, 1<<20)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(io.LimitReader(r, 1<<20))
}

// Lookup gives the project as it is: a folder has no stable ID.
func (f *FolderImpl) Lookup(_ context.Context, in source.LookupIn) (source.LookupOut, error) {
	return source.LookupOut{Project: in.Project}, nil
}

// Resolve reads the SHA256SUMS of the release.
func (f *FolderImpl) Resolve(ctx context.Context, in source.ResolveIn) (source.ResolveOut, error) {
	v := in.Version
	if v == source.Latest {
		b, err := f.small(ctx, in.Base+"/"+in.Project+"/latest")
		if err != nil {
			return source.ResolveOut{}, err
		}
		v = strings.TrimSpace(string(b))
		if !source.ValidVersion(v) {
			return source.ResolveOut{}, fmt.Errorf("the latest file holds %q, not X.Y.Z", plugin.CleanReason(v))
		}
	}
	b, err := f.small(ctx, in.Base+"/"+in.Project+"/"+v+"/"+source.SumsFile)
	if err != nil {
		return source.ResolveOut{}, err
	}
	out := source.ResolveOut{Version: v, Files: []string{source.SumsFile}, Evidence: map[string]string{}}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) == 2 && source.ValidName(fs[1]) && !slices.Contains(out.Files, fs[1]) {
			out.Files = append(out.Files, fs[1])
		}
	}
	for _, n := range out.Files {
		if e := strings.TrimSuffix(n, ".tar.gz") + ".sigstore.json"; strings.HasSuffix(n, ".tar.gz") && slices.Contains(out.Files, e) {
			out.Evidence[n] = e
		}
	}
	return out, nil
}

// Fetch downloads one file.
func (f *FolderImpl) Fetch(ctx context.Context, in source.FetchIn) (source.FetchOut, error) {
	r, err := f.get(ctx, in.Base+"/"+in.Project+"/"+in.Version+"/"+in.Name, in.Max)
	if err != nil {
		return source.FetchOut{}, err
	}
	defer func() { _ = r.Close() }()
	n, err := source.WriteNew(in.Dir, in.Name, r, in.Max)
	if err != nil {
		return source.FetchOut{}, err
	}
	return source.FetchOut{Size: n}, nil
}
