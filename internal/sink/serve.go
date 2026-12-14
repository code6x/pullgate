//go:build linux

package sink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/code6x/pullgate/internal/plugin"
)

// Impl is a sink plugin, as pullgate ships them: the plugin side of the
// contract.
type Impl interface {
	Describe() plugin.Description
	Publish(ctx context.Context, in PublishIn) PublishOut
	Check(ctx context.Context, in CheckIn) CheckOut
}

// Serve runs one operation of a sink plugin: it reads the request from
// stdin and writes one JSON answer to stdout. A bad request is a non-zero
// exit with a short reason on stderr.
func Serve(ctx context.Context, impl Impl, op string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, format+"\n", a...)
		return 2
	}
	var req plugin.Request
	raw, err := io.ReadAll(io.LimitReader(stdin, maxRequest+1))
	if err != nil || len(raw) > maxRequest {
		return fail("bad request: stdin cannot be read, or is larger than %d bytes", maxRequest)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return fail("bad request: not the JSON of the plugin protocol (%s)", plugin.CleanReason(err.Error()))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fail("bad request: more than one JSON value on stdin")
	}
	if req.Op != op || req.Contract != Type || req.ContractVersion != ContractVersion {
		return fail("bad request: op %q, contract %q version %d; this plugin is the %s contract version %d, called as %q", plugin.CleanReason(req.Op), plugin.CleanReason(req.Contract), req.ContractVersion, Type, ContractVersion, op)
	}
	var out any
	switch op {
	case plugin.Describe:
		out = impl.Describe()
	case OpPublish:
		var in PublishIn
		if err := json.Unmarshal(req.Data, &in); err != nil {
			return fail("bad request: the data of publish: %s", plugin.CleanReason(err.Error()))
		}
		if err := in.Event.Check(); err != nil {
			return fail("bad request: the event of publish: %s", err.Error())
		}
		out = impl.Publish(ctx, in)
	case OpPromotion:
		p, ok := impl.(Promoter)
		if !ok {
			return fail("unknown operation %q", plugin.CleanReason(op))
		}
		var in PromotionIn
		if err := json.Unmarshal(req.Data, &in); err != nil {
			return fail("bad request: the data of promotion: %s", plugin.CleanReason(err.Error()))
		}
		out = p.Promotion(ctx, in)
	case OpCheck:
		var in CheckIn
		if err := json.Unmarshal(req.Data, &in); err != nil {
			return fail("bad request: the data of check: %s", plugin.CleanReason(err.Error()))
		}
		out = impl.Check(ctx, in)
	default:
		return fail("unknown operation %q", plugin.CleanReason(op))
	}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		return fail("write the answer: %v", err)
	}
	return 0
}

// maxRequest is the largest request on stdin.
const maxRequest = 4 << 20

// MaxSecret is the largest secret file.
const MaxSecret = 4096

// ReadSecret reads a sink's secret file, as the sink's user: a regular
// file, not a symlink, owned by this user, readable by nobody else, at
// most MaxSecret bytes. One newline at the end is removed; any other
// space or control character is an error. The secret is never printed.
func ReadSecret(path string) (string, error) {
	if path == "" {
		return "", errors.New("no secret_file in the [[sink]] block. Fix: set secret_file")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // the secret_file of the host config
	if err != nil {
		return "", fmt.Errorf("the secret_file %s cannot be opened as the sink's user: %w. Fix: chown it to the sink's user, chmod 0600", path, errors.Unwrap(err))
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.Mode().IsRegular():
		return "", fmt.Errorf("the secret_file %s is not a regular file", path)
	case !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm()&0o177 != 0:
		return "", fmt.Errorf("the secret_file %s must be owned by the sink's user with mode 0600. Fix: chown SINK-USER %s; chmod 0600 %s", path, path, path)
	case fi.Size() > MaxSecret:
		return "", fmt.Errorf("the secret_file %s is larger than %d bytes", path, MaxSecret)
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxSecret+1))
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(string(b), "\n")
	for _, r := range s {
		if r <= ' ' || r >= 0x7f {
			return "", fmt.Errorf("the secret_file %s holds a space, a control character or a character that is not ASCII. Fix: write only the secret, with at most one newline at the end", path)
		}
	}
	if s == "" {
		return "", fmt.Errorf("the secret_file %s is empty", path)
	}
	return s, nil
}
