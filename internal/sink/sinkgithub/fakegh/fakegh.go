// Package fakegh is a fake GitHub deployments API, for tests. It never
// calls the real GitHub.
package fakegh

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Call is one request the server got.
type Call struct {
	Method, Path, Auth string
	Body               map[string]any
	// SHA is the ref of the deployment: of the create itself, or of the
	// deployment whose status this is.
	SHA string
}

// Format prints the call without Auth, for every verb, so a failed test
// that prints a call shows no token.
func (c Call) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "{%s %s SHA:%s Body:%v}", c.Method, c.Path, c.SHA, c.Body)
}

// Step is the call in short: "create SHA" or "STATE SHA DESCRIPTION".
func (c Call) Step() string {
	if c.Method != http.MethodPost {
		return c.Method + " " + c.Path
	}
	if strings.HasSuffix(c.Path, "/statuses") {
		return fmt.Sprintf("%v %s %v", c.Body["state"], c.SHA, c.Body["description"])
	}
	return "create " + c.SHA
}

// Server is the fake API.
type Server struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []Call           // the posts that were taken (201)
	all    []Call           // every request, also the refused ones
	ids    map[int64]string // deployment id -> ref
	nextID int64
	// Answer gives the HTTP code of a call (0: as GitHub would) and an
	// optional body. It runs before the call is taken.
	Answer func(c Call) (int, string)
	hang   chan struct{}
	// remote are the deployments of other environments, that the GETs
	// list (the promotion rule).
	remote []*Remote
}

// Remote is a deployment that another host posted, with its statuses.
type Remote struct {
	ID                     int64
	SHA, Task, Environment string
	Created                time.Time
	Statuses               []RemoteStatus
}

// RemoteStatus is one status of a Remote deployment.
type RemoteStatus struct {
	State   string
	Created time.Time
}

// AddRemote adds a deployment of another environment, and returns its id.
func (s *Server) AddRemote(env, sha, task string, created time.Time) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.remote = append(s.remote, &Remote{ID: s.nextID, SHA: sha, Task: task, Environment: env, Created: created})
	return s.nextID
}

// AddRemoteStatus adds a status to the Remote deployment id.
func (s *Server) AddRemoteStatus(id int64, state string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.remote {
		if r.ID == id {
			r.Statuses = append(r.Statuses, RemoteStatus{State: state, Created: at})
		}
	}
}

// Gets are the GET requests so far.
func (s *Server) Gets() []Call {
	var out []Call
	for _, c := range s.All() {
		if c.Method == http.MethodGet {
			out = append(out, c)
		}
	}
	return out
}

// page cuts a list as GitHub does with per_page and page.
func page[T any](r *http.Request, all []T) []T {
	per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if per <= 0 {
		per = 30
	}
	p, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if p <= 0 {
		p = 1
	}
	from := (p - 1) * per
	if from >= len(all) {
		return nil
	}
	return all[from:min(from+per, len(all))]
}

// list answers a GET of the remote deployments or of their statuses,
// newest first, as GitHub does.
func (s *Server) list(r *http.Request) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query()
	parts := strings.Split(r.URL.Path, "/")
	if parts[len(parts)-1] == "statuses" {
		id, _ := strconv.ParseInt(parts[len(parts)-2], 10, 64)
		var ss []map[string]any
		for _, d := range s.remote {
			if d.ID != id {
				continue
			}
			for i := len(d.Statuses) - 1; i >= 0; i-- {
				st := d.Statuses[i]
				ss = append(ss, map[string]any{"id": i + 1, "state": st.State, "created_at": st.Created.UTC().Format(time.RFC3339), "description": "pullgate", "creator": map[string]any{"login": "example"}})
			}
		}
		ss = page(r, ss)
		if ss == nil {
			return "[]"
		}
		b, _ := json.Marshal(ss)
		return string(b)
	}
	var ds []*Remote
	for _, d := range s.remote {
		if (q.Get("sha") == "" || q.Get("sha") == d.SHA) && (q.Get("environment") == "" || q.Get("environment") == d.Environment) && (q.Get("task") == "" || q.Get("task") == d.Task) {
			ds = append(ds, d)
		}
	}
	sort.SliceStable(ds, func(i, j int) bool { return ds[i].Created.After(ds[j].Created) })
	var out []map[string]any
	for _, d := range page(r, ds) {
		out = append(out, map[string]any{"id": d.ID, "sha": d.SHA, "ref": d.SHA, "task": d.Task, "environment": d.Environment, "created_at": d.Created.UTC().Format(time.RFC3339), "payload": map[string]any{}, "creator": map[string]any{"login": "example"}})
	}
	if out == nil {
		return "[]"
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// New starts a server on 127.0.0.1 (plain HTTP); it stops at the end of
// the test.
func New(t testing.TB) *Server {
	s := &Server{ids: map[int64]string{}, nextID: 1000}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Hang makes every call wait until the end of the test: a GitHub that
// never answers.
func (s *Server) Hang(t testing.TB) {
	s.mu.Lock()
	s.hang = make(chan struct{})
	h := s.hang
	s.mu.Unlock()
	t.Cleanup(func() { close(h) })
}

// Calls are the calls so far.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// All are all requests so far, also the refused ones and the GETs.
func (s *Server) All() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.all...)
}

// Steps are the posts so far, in short, that GitHub took (201).
func (s *Server) Steps() []string {
	var out []string
	for _, c := range s.Calls() {
		out = append(out, c.Step())
	}
	return out
}

// Reset forgets the calls.
func (s *Server) Reset() {
	s.mu.Lock()
	s.calls, s.all = nil, nil
	s.mu.Unlock()
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	h := s.hang
	s.mu.Unlock()
	if h != nil {
		select {
		case <-h:
		case <-r.Context().Done():
		}
		return
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	c := Call{Method: r.Method, Path: r.URL.RequestURI(), Auth: r.Header.Get("Authorization")}
	if len(b) > 0 {
		_ = json.Unmarshal(b, &c.Body)
	}
	s.mu.Lock()
	if c.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deployments") {
		c.SHA, _ = c.Body["ref"].(string)
	} else if parts := strings.Split(r.URL.Path, "/"); len(parts) > 2 && parts[len(parts)-1] == "statuses" {
		id, _ := strconv.ParseInt(parts[len(parts)-2], 10, 64)
		c.SHA = s.ids[id]
	}
	answer := s.Answer
	s.all = append(s.all, c)
	s.mu.Unlock()
	code, body := 0, ""
	if answer != nil {
		code, body = answer(c)
	}
	if code != 0 && code != http.StatusCreated {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
		return
	}
	if code == 0 && c.Method == http.MethodGet {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, s.list(r)) //nolint:gosec // a test server: JSON of the test's own data
		return
	}
	s.mu.Lock()
	s.calls = append(s.calls, c)
	s.nextID++
	id := s.nextID
	if c.SHA != "" && !strings.HasSuffix(r.URL.Path, "/statuses") {
		s.ids[id] = c.SHA
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
	if body == "" {
		body = fmt.Sprintf(`{"id": %d, "node_id": "x"}`, id)
	}
	_, _ = io.WriteString(w, body)
}
