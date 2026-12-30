package runtime

import (
	"context"
	"errors"
	"time"
)

// LaunchError is a launch that failed, with a stable, user-safe code.
type LaunchError struct {
	Code string
	Err  error
}

func (e *LaunchError) Error() string { return e.Code }
func (e *LaunchError) Unwrap() error { return e.Err }

// HealthCheck waits until the instance at endpoint is serving, or fails.
type HealthCheck func(ctx context.Context, endpoint string) error

// DefaultHealthCheck allows an app thirty seconds to answer GET /health.
func DefaultHealthCheck(ctx context.Context, endpoint string) error {
	return WaitHealthy(ctx, endpoint, healthBudget)
}

// Launch starts a new release for the first time and returns once it is
// healthy. It begins in the provision stage and calls stage on entering each
// later one ("release", then "health_check"); an error from stage stops the
// launch and is returned unchanged. The caller destroys the release if the
// launch fails, or if the release is not wanted after all.
func Launch(ctx context.Context, driver Driver, healthy HealthCheck, release Release, archive []byte, stage func(string) error) error {
	if err := driver.Prepare(ctx, release, archive); err != nil {
		return launchFailure("provision_failed", err)
	}
	if err := stage("release"); err != nil {
		return err
	}
	instance, err := driver.Start(ctx, release)
	if err != nil {
		return launchFailure("release_failed", err)
	}
	if err := stage("health_check"); err != nil {
		return err
	}
	if err := healthy(ctx, instance.Endpoint); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &LaunchError{Code: "health_check_failed", Err: err}
	}
	return nil
}

// launchFailure keeps "the runtime is down" distinct from "this release failed".
func launchFailure(code string, err error) error {
	if errors.Is(err, ErrUnavailable) {
		code = "runtime_unavailable"
	}
	return &LaunchError{Code: code, Err: err}
}

// destroyTimeout bounds removing one release after its launch ended.
const destroyTimeout = 30 * time.Second

// Discard removes a release that did not go live. It works even when ctx has
// already ended, which is often why the launch did.
func Discard(ctx context.Context, driver Driver, release Release) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), destroyTimeout)
	defer cancel()
	return driver.Destroy(ctx, release)
}
