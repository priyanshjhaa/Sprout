// sprout-runner runs on the machine that builds and runs untrusted
// applications. It always calls the Sprout API and never listens for
// commands. The only thing it listens for is visitors to the apps it serves.
// It must stay free of the database: a test checks what it links.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/apiclient"
	"github.com/priyanshjhaa/Sprout/backend/internal/secret"
)

const (
	userAgent      = "sprout-runner/dev"
	requestTimeout = 15 * time.Second
	// tokenPrefix mirrors runner.Prefix; a test keeps them equal. Importing
	// that package would link the database driver into this program.
	tokenPrefix = "sprout_run_"
)

const usage = `sprout-runner builds and runs applications for a Sprout installation.

Usage:
  sprout-runner check   confirm that Sprout recognises this runner
  sprout-runner work    build, run and serve apps until stopped

Environment:
  SPROUT_API_URL             Sprout's API address (https, or http on this machine)
  SPROUT_RUNNER_TOKEN_FILE   file holding this runner's token, readable only by its owner

For work only:
  SPROUT_RUNNER_DIR          private (0700) directory for packages, releases and
                             the list of apps to serve
  SPROUT_APPS_ADDRESS        where visitors reach apps (default 127.0.0.1:8081)
  SPROUT_APPS_DOMAIN         apps are at {app}.{workspace}.{domain} (default localhost)

These protect this machine from strangers' code. Relax them only for practice:
  SPROUT_CONTAINER_RUNTIME   runsc (gVisor, the default) or runc, which shares the
                             machine's kernel with apps
  SPROUT_APP_NETWORK         web-only (the default, needs deploy/runner/sprout-egress)
                             or open
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// Exit codes: 0 success, 1 Sprout could not be asked (worth retrying), 2 a
// mistake that retrying cannot fix: usage, configuration or a refused token.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) != 1 || (args[0] != "check" && args[0] != "work") {
		fmt.Fprint(stderr, usage)
		return 2
	}
	client, err := newClient(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "sprout-runner:", err)
		return 2
	}
	if args[0] == "work" {
		return work(ctx, client, getenv, stderr)
	}
	return check(ctx, client, stdout, stderr)
}

func check(ctx context.Context, client *apiclient.Client, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	self, err := client.RunnerSelf(ctx)
	if refused(err) {
		fmt.Fprintln(stderr, "sprout-runner:", errRefused)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "sprout-runner: cannot confirm with Sprout:", err)
		return 1
	}
	fmt.Fprintf(stdout, "Sprout recognises this runner as %s (%s)\n", self.Name, self.ID)
	return 0
}

func newClient(getenv func(string) string) (*apiclient.Client, error) {
	address, path := getenv("SPROUT_API_URL"), getenv("SPROUT_RUNNER_TOKEN_FILE")
	if address == "" || path == "" {
		return nil, errors.New("SPROUT_API_URL and SPROUT_RUNNER_TOKEN_FILE are both required")
	}
	token, err := readToken(path)
	if err != nil {
		return nil, fmt.Errorf("SPROUT_RUNNER_TOKEN_FILE: %w", err)
	}
	return apiclient.New(address, token, userAgent)
}

// readToken refuses a file other users could read, the way ssh treats a
// private key. Errors never include the file's content.
func readToken(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s can be read by other users; run `chmod 600 %s`", path, path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, 1<<10))
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if !secret.WellFormed(tokenPrefix, token) {
		return "", fmt.Errorf("%s does not hold a runner token (%s followed by 52 letters and digits)", path, tokenPrefix)
	}
	return token, nil
}
