// Package buildjob runs real deployments (Node apps, Python apps and static
// sites) on the deployment worker: it loads an uploaded source archive, has it
// built (here, or by a runner on another machine), stores the output as an
// artifact, then provisions, starts and health-checks the release through the
// runtime driver. Only a release that answers /health is reported live.
package buildjob

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	"github.com/priyanshjhaa/Sprout/backend/internal/deployment"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/staticsite"
)

// Builder turns source into a release. *build.Builder does it on this machine;
// *buildqueue.Queue hands it to a runner and waits. inspected is called once,
// when the kind of app is known and the build itself is about to start.
type Builder interface {
	Build(ctx context.Context, job build.Job, inspected func(runtime string) error) (build.Output, error)
}

// HealthCheck waits until the instance at endpoint is serving, or fails.
type HealthCheck func(ctx context.Context, endpoint string) error

// DefaultHealthCheck allows an app thirty seconds to answer GET /health.
func DefaultHealthCheck(ctx context.Context, endpoint string) error {
	return rt.WaitHealthy(ctx, endpoint, 30*time.Second)
}

// Runner is the deployment.Runner for this process. Simulations are delegated
// unchanged; real builds use the stores, builder and runtime driver.
type Runner struct {
	sources, artifacts *artifact.Store
	builder            Builder
	driver             rt.Driver
	healthy            HealthCheck
	simulation         deployment.Runner
	logger             *slog.Logger
}

func NewRunner(sources, artifacts *artifact.Store, builder Builder, driver rt.Driver, healthy HealthCheck, simulation deployment.Runner, logger *slog.Logger) *Runner {
	return &Runner{sources: sources, artifacts: artifacts, builder: builder, driver: driver, healthy: healthy, simulation: simulation, logger: logger}
}

func (r *Runner) Run(ctx context.Context, work deployment.Work, steps deployment.Steps) (deployment.Outcome, error) {
	if work.Simulated {
		return r.simulation.Run(ctx, work, steps)
	}
	if work.Source == nil {
		return deployment.Outcome{}, &deployment.Failure{Code: "source_missing"}
	}
	if err := steps.Begin("source"); err != nil {
		return deployment.Outcome{}, err
	}
	data, err := r.sources.Load(ctx, *work.Source)
	if err != nil {
		return deployment.Outcome{}, classify(err)
	}
	output, err := r.builder.Build(ctx, build.Job{ID: work.DeploymentID, Source: data}, func(runtime string) error {
		if err := steps.SetRuntime(runtime); err != nil {
			return err
		}
		if err := steps.Complete("source"); err != nil {
			return err
		}
		return steps.Begin("build")
	})
	if err != nil {
		return deployment.Outcome{}, classify(err)
	}
	if err := steps.Complete("build"); err != nil {
		return deployment.Outcome{}, err
	}
	if err := steps.Begin("package"); err != nil {
		return deployment.Outcome{}, err
	}
	stored, err := r.artifacts.Save(ctx, output.Archive)
	if err != nil {
		return deployment.Outcome{}, classify(err)
	}
	// From here the artifact exists, so it is always returned: if anything
	// below fails, Release sees it and deletes it.
	outcome := deployment.Outcome{Artifact: &stored}
	if err := steps.Complete("package"); err != nil {
		return outcome, err
	}
	if output.Runtime == rt.RuntimeStatic {
		return goLiveStatic(output.Archive, outcome, steps)
	}
	return r.goLive(ctx, work, output.Runtime, output.Archive, outcome, steps)
}

// goLiveStatic finishes a static release. Its files are the stored artifact, so
// there is nothing to provision or start; the health check proves the stored
// site can actually be served. It never touches the runtime driver.
func goLiveStatic(archive []byte, outcome deployment.Outcome, steps deployment.Steps) (deployment.Outcome, error) {
	for _, stage := range []string{"provision", "release"} {
		if err := steps.Begin(stage); err != nil {
			return outcome, err
		}
		if err := steps.Complete(stage); err != nil {
			return outcome, err
		}
	}
	if err := steps.Begin("health_check"); err != nil {
		return outcome, err
	}
	if _, err := staticsite.Load(archive); err != nil {
		return outcome, &deployment.Failure{Code: "health_check_failed", Err: err}
	}
	if err := steps.Complete("health_check"); err != nil {
		return outcome, err
	}
	outcome.Live = true
	return outcome, nil
}

// goLive provisions the release, starts it, and waits for it to be healthy.
// Provisioned is set before the first driver call so Release cleans up even
// when a call fails halfway.
func (r *Runner) goLive(ctx context.Context, work deployment.Work, kind string, archive []byte, outcome deployment.Outcome, steps deployment.Steps) (deployment.Outcome, error) {
	release := rt.Release{ApplicationID: work.ApplicationID, DeploymentID: work.DeploymentID, Runtime: kind}
	if err := steps.Begin("provision"); err != nil {
		return outcome, err
	}
	outcome.Provisioned = true
	if err := r.driver.Prepare(ctx, release, archive); err != nil {
		return outcome, runtimeFailure("provision_failed", err)
	}
	if err := steps.Complete("provision"); err != nil {
		return outcome, err
	}
	if err := steps.Begin("release"); err != nil {
		return outcome, err
	}
	instance, err := r.driver.Start(ctx, release)
	if err != nil {
		return outcome, runtimeFailure("release_failed", err)
	}
	if err := steps.Complete("release"); err != nil {
		return outcome, err
	}
	if err := steps.Begin("health_check"); err != nil {
		return outcome, err
	}
	if err := r.healthy(ctx, instance.Endpoint); err != nil {
		if ctx.Err() != nil {
			return outcome, ctx.Err()
		}
		return outcome, &deployment.Failure{Code: "health_check_failed", Err: err}
	}
	if err := steps.Complete("health_check"); err != nil {
		return outcome, err
	}
	outcome.Live = true
	return outcome, nil
}

// runtimeFailure keeps "the runtime is down" distinct from "this release failed".
func runtimeFailure(code string, err error) error {
	if errors.Is(err, rt.ErrUnavailable) {
		code = "runtime_unavailable"
	}
	return &deployment.Failure{Code: code, Err: err}
}

// Release deletes the uploaded source, which is never needed after a build.
// Unless the deployment went live, it also removes the runtime resources and
// the artifact; if it did, the application's earlier releases are retired.
func (r *Runner) Release(ctx context.Context, work deployment.Work, outcome deployment.Outcome, kept bool) {
	if work.Simulated {
		r.simulation.Release(ctx, work, outcome, kept)
		return
	}
	if work.Source != nil {
		r.remove(ctx, r.sources, *work.Source, "source", work.DeploymentID)
	}
	if outcome.Provisioned {
		release := rt.Release{ApplicationID: work.ApplicationID, DeploymentID: work.DeploymentID}
		if kept {
			r.retireSuperseded(ctx, release)
		} else if err := r.driver.Destroy(ctx, release); err != nil {
			// The startup cleanup reclaims anything left here.
			r.logger.Error("release cleanup failed", "deployment_id", work.DeploymentID)
		}
	}
	if outcome.Artifact != nil && !kept {
		r.remove(ctx, r.artifacts, *outcome.Artifact, "artifact", work.DeploymentID)
	}
}

// retireSuperseded stops the application's previous releases now that this one
// is live. Their artifacts stay, so they remain candidates for rollback.
func (r *Runner) retireSuperseded(ctx context.Context, live rt.Release) {
	inventory, err := r.driver.List(ctx)
	if err != nil {
		r.logger.Error("could not list superseded releases", "deployment_id", live.DeploymentID)
		return
	}
	seen := map[string]bool{live.DeploymentID: true}
	for _, old := range append(inventory.Containers, inventory.Releases...) {
		if old.ApplicationID != live.ApplicationID || seen[old.DeploymentID] {
			continue
		}
		seen[old.DeploymentID] = true
		if err := r.driver.Destroy(ctx, old); err != nil {
			r.logger.Error("superseded release cleanup failed", "deployment_id", old.DeploymentID)
		}
	}
}

func (r *Runner) remove(ctx context.Context, store *artifact.Store, blob artifact.Descriptor, kind, deploymentID string) {
	if err := store.Delete(ctx, blob); err != nil && !errors.Is(err, artifact.ErrMissing) {
		// The startup sweep reclaims anything left here.
		r.logger.Error("build cleanup failed", "kind", kind, "deployment_id", deploymentID)
	}
}

// classify gives failures from loading, building and storing their code.
// Anything else, including progress persistence errors and cancellation,
// passes through for the manager to map. Runtime failures are classified
// where they happen (runtimeFailure and goLive), because the same driver
// error means different things per stage.
func classify(err error) error {
	var failure *build.Failure
	switch {
	case errors.As(err, &failure):
		return &deployment.Failure{Code: failure.Code, Err: err}
	case errors.Is(err, artifact.ErrMissing), errors.Is(err, artifact.ErrCorrupt):
		return &deployment.Failure{Code: "source_unavailable", Err: err}
	case errors.Is(err, artifact.ErrStorage):
		return &deployment.Failure{Code: artifact.ErrStorage.Error(), Err: err}
	}
	return err
}
