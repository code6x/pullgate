package verifygh

import (
	"context"
	"os"

	"github.com/code6x/pullgate/internal/ghkeep"
)

// DefaultGH is the gh of the host. When the settings name no gh,
// verify-gh uses it when it passes the rule of install.sh, else the kept
// pinned gh (defaultGH).
const DefaultGH = ghkeep.HostGH

// checkKept checks a gh of the settings that is in the folder of the kept
// pinned gh as a kept copy (its recorded SHA-256), so a changed copy
// never runs.
func checkKept(gh string) error {
	return ghkeep.Rule{UID: uint32(os.Getuid())}.CheckIfKept(gh) //nolint:gosec // a uid fits
}

// defaultGH picks the gh when the settings name none: the host's gh, else
// the pinned gh that install.sh keeps (DESIGN.md section 19).
func defaultGH(ctx context.Context) (string, error) {
	c, err := ghkeep.Rule{UID: uint32(os.Getuid())}.Pick(ctx) //nolint:gosec // a uid fits
	return c.Path, err
}
