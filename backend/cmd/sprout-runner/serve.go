package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/apiclient"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	"github.com/priyanshjhaa/Sprout/backend/internal/buildbox"
	"github.com/priyanshjhaa/Sprout/backend/internal/config"
	"github.com/priyanshjhaa/Sprout/backend/internal/nodeapp"
	"github.com/priyanshjhaa/Sprout/backend/internal/pythonapp"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/sandbox"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
)

type settings struct {
	directory string
	apps      config.Apps
	runtime   string // container runtime
	network   string // app network policy
}

// loadSettings defaults to the safe choices, unlike the API on a developer's
// machine: forgetting a setting must not quietly remove a wall.
func loadSettings(getenv func(string) string) (settings, error) {
	loaded := settings{directory: getenv("SPROUT_RUNNER_DIR"), runtime: getenv("SPROUT_CONTAINER_RUNTIME"), network: getenv("SPROUT_APP_NETWORK")}
	var err error
	if loaded.apps, err = config.LoadApps(func(key string) (string, bool) { value := getenv(key); return value, value != "" }); err != nil {
		return settings{}, err
	}
	if loaded.runtime == "" {
		loaded.runtime = sandbox.GVisor
	}
	if loaded.runtime, err = sandbox.Parse(loaded.runtime); err != nil {
		return settings{}, errors.New("SPROUT_CONTAINER_RUNTIME must be runsc or runc")
	}
	switch loaded.network {
	case "":
		loaded.network = rt.EgressWebOnly
	case rt.EgressWebOnly, "open":
	default:
		return settings{}, errors.New("SPROUT_APP_NETWORK must be web-only or open")
	}
	info, err := os.Stat(loaded.directory)
	if err != nil || !filepath.IsAbs(loaded.directory) || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return settings{}, errors.New("SPROUT_RUNNER_DIR must be an existing absolute directory private to this user (0700)")
	}
	for _, name := range []string{"packages", "releases"} {
		if err := os.Mkdir(filepath.Join(loaded.directory, name), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return settings{}, fmt.Errorf("SPROUT_RUNNER_DIR: %w", err)
		}
	}
	return loaded, nil
}

func work(ctx context.Context, client *apiclient.Client, getenv func(string) string, stderr io.Writer) int {
	settings, err := loadSettings(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "sprout-runner:", err)
		return 2
	}
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	err = serve(ctx, client, settings, logger)
	switch {
	case errors.Is(err, errRefused):
		fmt.Fprintln(stderr, "sprout-runner:", err)
		return 2
	case err != nil:
		fmt.Fprintln(stderr, "sprout-runner:", err)
		return 1
	}
	logger.Info("stopped")
	return 0
}

// serve checks that this machine is fit for strangers' code, then does four
// things at once until ctx ends or one of them fails: follow the wish list,
// keep its releases in stock, serve visitors, and do jobs.
func serve(ctx context.Context, client *apiclient.Client, settings settings, logger *slog.Logger) error {
	builder, err := build.NewDocker(filepath.Join(settings.directory, "packages"), settings.runtime)
	if err != nil {
		return err
	}
	if err := sandbox.Require(ctx, settings.runtime); err != nil {
		return fmt.Errorf("Docker is not running here, or does not offer %s", settings.runtime)
	}
	if err := buildbox.Sweep(ctx); err != nil {
		return errors.New("cannot remove build containers left by an earlier run")
	}
	driver, err := rt.NewDocker(nodeapp.DefaultImage, pythonapp.DefaultImage)
	if err != nil {
		return err
	}
	driver.WithSandbox(settings.runtime).WithEgress(settings.network)
	if err := driver.CheckEgress(ctx); err != nil {
		return fmt.Errorf("the web-only network rules are not in force; run sprout-egress apply: %w", err)
	}
	// Take the port before anything else is running.
	listener, err := net.Listen("tcp", settings.apps.Address)
	if err != nil {
		return err
	}
	defer listener.Close()

	store := &releaseStore{directory: filepath.Join(settings.directory, "releases"), fetch: func(ctx context.Context, id string) ([]byte, error) {
		return client.LiveRelease(ctx, id, source.MaxArtifactBytes)
	}}
	wishes := newWishes(client, store, filepath.Join(settings.directory, "apps.json"), logger, time.Second)
	restored, err := wishes.restore()
	if err != nil {
		return err
	}
	if !restored {
		// Without any list, cleaning up would remove every app's files.
		if err := wishes.follow(ctx, true); err != nil || ctx.Err() != nil {
			return err
		}
	}
	apps, err := rt.StartApps(ctx, driver, settings.apps.Domain, wishes.route, wishes.desired, store, logger)
	if err != nil {
		return fmt.Errorf("starting the application runtime: %w", err)
	}
	defer apps.Close()
	wishes.tell(apps.Kick)
	logger.Info("ready", "runtime", settings.runtime, "app_network", settings.network, "address", listener.Addr().String(), "domain", settings.apps.Domain)

	jobs := &worker{client: client, builder: builder, driver: driver, healthy: rt.DefaultHealthCheck, store: store, wishes: wishes, logger: logger, heartbeat: heartbeatEvery, pause: time.Second}
	return together(ctx,
		func(ctx context.Context) error { return wishes.follow(ctx, false) },
		func(ctx context.Context) error { return visitors(ctx, listener, apps.Server("")) },
		wishes.stock,
		jobs.run,
	)
}

// together runs every task until ctx ends or one fails, then stops the others,
// waits for all of them and returns the first failure.
func together(ctx context.Context, tasks ...func(context.Context) error) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var running sync.WaitGroup
	failed := make(chan error, len(tasks))
	for _, task := range tasks {
		running.Go(func() {
			if err := task(ctx); err != nil {
				failed <- err
				stop()
			}
		})
	}
	running.Wait()
	select {
	case err := <-failed:
		return err
	default:
		return nil
	}
}

// visitors serves until ctx ends, then lets requests in progress finish.
func visitors(ctx context.Context, listener net.Listener, server *http.Server) error {
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(listener) }()
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	}
	finishing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if server.Shutdown(finishing) != nil {
		_ = server.Close()
	}
	return nil
}
