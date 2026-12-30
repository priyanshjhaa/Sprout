package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	"github.com/priyanshjhaa/Sprout/backend/internal/buildjob"
	"github.com/priyanshjhaa/Sprout/backend/internal/config"
	"github.com/priyanshjhaa/Sprout/backend/internal/deployment"
	"github.com/priyanshjhaa/Sprout/backend/internal/nodeapp"
	"github.com/priyanshjhaa/Sprout/backend/internal/pythonapp"
	"github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/sandbox"
)

// local is everything that builds and runs strangers' code on this machine. It
// exists only for development: with runners, the API never touches Docker.
type local struct {
	builder *build.Builder
	host    *buildjob.LocalHost
	apps    *runtime.Apps
}

// startLocal must run once the worker lock is held, when nothing else can be
// starting releases.
func startLocal(ctx context.Context, builds config.LocalBuilds, apps config.Apps, repository *deployment.SQLRepository, artifacts *artifact.Store, logger *slog.Logger) (*local, error) {
	// Every build and app container runs under one named runtime. Check the
	// Docker host has it now, so a missing gVisor stops startup instead of
	// failing each build, and never falls back to runc.
	if err := sandbox.Require(ctx, builds.ContainerRuntime); err != nil {
		return nil, fmt.Errorf("SPROUT_CONTAINER_RUNTIME=%s is not installed on the Docker host: %w", builds.ContainerRuntime, err)
	}
	builder, err := build.NewDocker(builds.PackageCacheDirectory, builds.ContainerRuntime)
	if err != nil {
		return nil, fmt.Errorf("SPROUT_PACKAGE_CACHE_DIR: %w", err)
	}
	driver, err := runtime.NewDocker(nodeapp.DefaultImage, pythonapp.DefaultImage)
	if err != nil {
		return nil, err
	}
	driver.WithSandbox(builds.ContainerRuntime).WithEgress(builds.AppNetwork)
	// In web-only mode the host's firewall must already be in force: prove it
	// from inside the app network before any app can start.
	if err := driver.CheckEgress(ctx); err != nil {
		return nil, fmt.Errorf("SPROUT_APP_NETWORK=web-only but the host's network rules are not in force; run deploy/runner/sprout-egress apply: %w", err)
	}
	logger.Info("container settings", "runtime", builds.ContainerRuntime, "app_network", builds.AppNetwork)
	running, err := runtime.StartApps(ctx, driver, apps.Domain, repository.LiveRoute, repository.RuntimeDesired, artifacts, logger)
	if err != nil {
		return nil, fmt.Errorf("starting the application runtime; is Docker running? %w", err)
	}
	return &local{builder: builder, host: buildjob.NewLocalHost(driver, runtime.DefaultHealthCheck, logger), apps: running}, nil
}
