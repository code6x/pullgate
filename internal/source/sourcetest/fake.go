// Package sourcetest is the conformance suite of the release source
// contract (DESIGN.md section 31), with fake servers: a fake GitHub (its
// release files and the API of its releases) and a plain folder on a
// web server with SHA256SUMS. It also holds Folder, a second source for
// tests: the files of a release in BASE/PROJECT/X.Y.Z/, listed in its
// SHA256SUMS. No test calls a real server.
package sourcetest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code6x/pullgate/internal/source"
)

// Layout is the form of the URLs of a fake server.
type Layout int

const (
	// GitHub: /OWNER/REPO/releases/download/vX.Y.Z/NAME, and the API
	// under /api/v3.
	GitHub Layout = iota
	// Folder: /files/PROJECT/X.Y.Z/NAME, and /files/PROJECT/latest (one
	// line: X.Y.Z).
	Folder
)

// Server is a fake release server on http://127.0.0.1:PORT.
type Server struct {
	Layout Layout
	// Project is the project of the fake: OWNER/REPO.
	Project string
	// RepoID is the stable ID that the fake GitHub API gives.
	RepoID int64

	mu       sync.Mutex
	releases map[string]map[string][]byte // version: name: body
	order    []string                     // versions, oldest first
	slow     bool
	hits     []string
	srv      *httptest.Server
}

// NewServer starts a fake server for project.
func NewServer(t testing.TB, layout Layout, project string) *Server {
	t.Helper()
	s := &Server{Layout: layout, Project: project, RepoID: 4242, releases: map[string]map[string][]byte{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

// URL is the URL of the server: http://127.0.0.1:PORT.
func (s *Server) URL() string { return s.srv.URL }

// Ref is the source ref of the project on this server.
func (s *Server) Ref() source.Ref {
	if s.Layout == Folder {
		return source.Ref{Base: s.srv.URL + "/files", Project: s.Project}
	}
	return source.Ref{Base: s.srv.URL, Project: s.Project}
}

// Publish adds the release version with files (name: body), and a
// SHA256SUMS of every file. Each FILE.tar.gz without a bundle gets the
// bundle FILE.sigstore.json ("{}").
func (s *Server) Publish(version string, files map[string][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := map[string][]byte{}
	for n, b := range files {
		rel[n] = b
		if strings.HasSuffix(n, ".tar.gz") {
			bn := strings.TrimSuffix(n, ".tar.gz") + ".sigstore.json"
			if _, ok := files[bn]; !ok {
				rel[bn] = []byte("{}")
			}
		}
	}
	if _, ok := rel[source.SumsFile]; !ok {
		names := make([]string, 0, len(rel))
		for n := range rel {
			names = append(names, n)
		}
		sort.Strings(names)
		var sums strings.Builder
		for _, n := range names {
			h := sha256.Sum256(rel[n])
			sums.WriteString(hex.EncodeToString(h[:]) + "  " + n + "\n")
		}
		rel[source.SumsFile] = []byte(sums.String())
	}
	if _, ok := s.releases[version]; !ok {
		s.order = append(s.order, version)
	}
	s.releases[version] = rel
}

// Set sets the file name of the release version to body (nil removes
// it), with no change to SHA256SUMS.
func (s *Server) Set(version, name string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if body == nil {
		delete(s.releases[version], name)
		return
	}
	s.releases[version][name] = body
}

// Slow makes every answer wait 30 seconds (or until the client gives
// up).
func (s *Server) Slow(on bool) {
	s.mu.Lock()
	s.slow = on
	s.mu.Unlock()
}

// Hits are the paths that were asked for.
func (s *Server) Hits() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits...)
}

func (s *Server) serve(w http.ResponseWriter, q *http.Request) {
	s.mu.Lock()
	slow := s.slow
	s.hits = append(s.hits, q.URL.Path)
	s.mu.Unlock()
	if slow {
		select {
		case <-q.Context().Done():
		case <-time.After(30 * time.Second):
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := q.URL.Path
	if s.Layout == Folder {
		rest, ok := strings.CutPrefix(p, "/files/"+s.Project+"/")
		if !ok {
			http.NotFound(w, q)
			return
		}
		if rest == "latest" && len(s.order) > 0 {
			_, _ = w.Write([]byte(s.order[len(s.order)-1] + "\n"))
			return
		}
		v, name, _ := strings.Cut(rest, "/")
		if b, ok := s.releases[v][name]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, q)
		return
	}
	// GitHub finds a repository in any case.
	if pre := "/api/v3/repos/" + s.Project; len(p) >= len(pre) && strings.EqualFold(p[:len(pre)], pre) {
		rest := p[len(pre):]
		var v string
		switch {
		case rest == "":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": s.RepoID, "full_name": s.Project})
			return
		case rest == "/releases/latest" && len(s.order) > 0:
			v = s.order[len(s.order)-1]
		case strings.HasPrefix(rest, "/releases/tags/v"):
			v = strings.TrimPrefix(rest, "/releases/tags/v")
		}
		rel, ok := s.releases[v]
		if !ok {
			http.NotFound(w, q)
			return
		}
		var assets []map[string]string
		names := make([]string, 0, len(rel))
		for n := range rel {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			assets = append(assets, map[string]string{"name": n})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v" + v, "assets": assets})
		return
	}
	rest, ok := strings.CutPrefix(p, "/"+s.Project+"/releases/download/v")
	if !ok {
		http.NotFound(w, q)
		return
	}
	v, name, _ := strings.Cut(rest, "/")
	if b, ok := s.releases[v][name]; ok {
		_, _ = w.Write(b)
		return
	}
	http.NotFound(w, q)
}
