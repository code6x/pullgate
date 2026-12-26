//go:build !linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/code6x/pullgate/internal/selfupdate"
	"github.com/code6x/pullgate/internal/verify"
	"github.com/code6x/pullgate/internal/verify/verifygh"
)

// verifyRelease is "pullgate verify-release": the check of a release
// archive of pullgate by the installed pullgate, for install.ps1 and
// install-macos.sh (DESIGN.md sections 16, 29, "Windows" and "macOS"). It uses verify-gh in this
// process, with the policy that is built into the binary. The archive and
// the bundle must be files that no other user can change.
func verifyRelease(ctx context.Context, args []string, out io.Writer) error {
	vf := flag.NewFlagSet("verify-release", flag.ContinueOnError)
	vf.SetOutput(io.Discard)
	file := vf.String("file", "", "")
	bundle := vf.String("bundle", "", "")
	sum := vf.String("sha256", "", "")
	gh := vf.String("gh", verifygh.DefaultGH, "")
	if err := vf.Parse(args); err != nil || vf.NArg() > 0 || *file == "" || *bundle == "" || *sum == "" {
		return errors.New("invalid verify-release arguments. Fix: give pullgate verify-release --file FILE --bundle FILE --sha256 HEX [--gh PATH]")
	}
	settings, _ := json.Marshal(verifygh.Settings{GH: *gh})
	ctx, cancel := context.WithTimeout(ctx, verify.BuiltinTimeout)
	defer cancel()
	claims, err := selfupdate.VerifyRelease(ctx, selfupdate.ReleaseVerifier(), verify.GH, settings, *file, *bundle, *sum, 0)
	if err != nil {
		return fmt.Errorf("verify-release: %w", err)
	}
	_, err = fmt.Fprintf(out, "verified %s (SHA-256 %s): built by %s on a %s runner\n", claims.SubjectName, claims.SubjectSHA256, claims.Workflow, claims.Runner)
	return err
}
