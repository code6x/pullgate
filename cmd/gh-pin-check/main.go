// Command gh-pin-check is the monthly check of the gh that install.sh
// pins. It runs in .github/workflows/gh-pin.yml and is not part of a
// release. See internal/ghpin and docs/releasing.md, "Move the pinned gh".
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"time"

	"github.com/code6x/pullgate/internal/ghpin"
)

func main() {
	cfg := ghpin.Config{Out: os.Stdout, HTTP: &http.Client{Timeout: 5 * time.Minute}}
	flag.StringVar(&cfg.InstallScript, "install", "install.sh", "path of install.sh")
	flag.StringVar(&cfg.Repo, "repo", os.Getenv("GITHUB_REPOSITORY"), "OWNER/NAME of the repository where the issue goes")
	flag.StringVar(&cfg.APIURL, "api", "https://api.github.com", "the GitHub API")
	flag.StringVar(&cfg.DownloadURL, "download", "https://github.com", "where release files are downloaded")
	flag.Parse()
	cfg.Token = os.Getenv("GITHUB_TOKEN")
	if p, err := exec.LookPath("gh"); err == nil {
		cfg.GhPath = p
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := ghpin.Run(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, "gh-pin-check:", err)
		os.Exit(1)
	}
}
