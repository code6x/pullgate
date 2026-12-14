//go:build linux

// Package firstparty runs the plugins that pullgate ships: "pullgate
// plugin NAME OP" (DESIGN.md section 27). The catalog names them like any
// other plugin; this is only their code.
package firstparty

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"

	"github.com/code6x/pullgate/internal/channel/channeltelegram"

	"github.com/code6x/pullgate/internal/sink"
	"github.com/code6x/pullgate/internal/sink/sinkgithub"
	"github.com/code6x/pullgate/internal/sink/sinkhttp"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/source/sourcegithub"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"
	"github.com/code6x/pullgate/internal/verify/verifysigstore"
)

// Names are the plugins that pullgate ships.
var Names = []string{"sink-http", "sink-github", "verify-gh", "verify-sigstore", "source-github", "channel-telegram"}

// SetVersion sets the version that describe reports.
func SetVersion(v string) {
	sinkhttp.Version, sinkgithub.Version, verifygh.Version, verifysigstore.Version, sourcegithub.Version, channeltelegram.Version = v, v, v, v, v, v
}

// Main runs "pullgate plugin NAME OP" and returns the exit code.
func Main(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 2 || !slices.Contains(Names, args[0]) {
		_, _ = fmt.Fprintf(stderr, "pullgate plugin: give NAME OP; NAME is one of %v. The catalog starts this; do not run it by hand\n", Names)
		return 64
	}
	switch args[0] {
	case "sink-http":
		return sink.Serve(ctx, &sinkhttp.Impl{}, args[1], stdin, stdout, stderr)
	case "sink-github":
		return sink.Serve(ctx, &sinkgithub.Impl{}, args[1], stdin, stdout, stderr)
	case "verify-gh":
		return verify.Serve(ctx, &verifygh.Impl{}, args[1], stdin, stdout, stderr)
	case "verify-sigstore":
		return verify.Serve(ctx, &verifysigstore.Impl{}, args[1], stdin, stdout, stderr)
	case "source-github":
		return source.Serve(ctx, &sourcegithub.Impl{}, args[1], stdin, stdout, stderr)
	case "channel-telegram":
		// A long-running channel (DESIGN.md section 30): pullgate
		// channel-exec starts its serve. Its log goes to stderr, the
		// journal of its unit.
		return channeltelegram.Serve(ctx, slog.New(slog.NewTextHandler(stderr, nil)), args[1], stdin, stdout, stderr)
	}
	return 64
}
