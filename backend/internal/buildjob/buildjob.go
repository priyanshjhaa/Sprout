// Package buildjob runs real deployments (Node apps, Python apps and static
// sites) on the deployment worker: it loads an uploaded source archive, has it
// built, stores the output as an artifact, then has the release provisioned,
// started and health-checked. Building and running happen on this machine or on
// a runner; this package does not know which. Only a release that answers /health is reported live.
package buildjob

import (
	"context"
	"errors"
	"log/slog"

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

// Host is where finished server apps run. LocalHost runs them on this machine;
// *jobqueue.Queue has a runner do it. Static sites never need one.
type Host interface {
	// Launch starts a release and returns once it is healthy. It begins in the
	// provision stage and calls stage on entering each later one.
	Launch(ctx context.Context, release rt.Release, stored artifact.Descriptor, archive []byte, stage func(string) error) error
	// Settle is called once after every Launch, when the deployment's outcome
	// is recorded: keep reports whether the release is now the live one.
	Settle(ctx context.Context, release rt.Release, keep bool)
}

// Runner is the deployment.Runner for this process. Simulations are delegated
// unchanged; real builds use the stores, builder and runtime driver.
type Runner struct {
	sources, artifacts *artifact.Store
	builder            Builder
	host               Host
	simulation         deployment.Runner
	logger             *slog.Logger
	onLive             func()
}

func NewRunner(sources, artifacts *artifact.Store, builder Builder, host Host, simulation deployment.Runner, logger *slog.Logger) *Runner {
	return &Runner{sources: sources, artifacts: artifacts, builder: builder, host: host, simulation: simulation, logger: logger}
}

// OnLive registers a callback for when a new release has become the live one.
// It must not block.
func (r *Runner) OnLive(callback func()) { r.onLive = callback }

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

// goLive has the host start the release and records each stage as it passes.
// Provisioned is set first so Release cleans up even when it fails halfway.
func (r *Runner) goLive(ctx context.Context, work deployment.Work, kind string, archive []byte, outcome deployment.Outcome, steps deployment.Steps) (deployment.Outcome, error) {
	release := rt.Release{ApplicationID: work.ApplicationID, DeploymentID: work.DeploymentID, Runtime: kind}
	current := "provision"
	if err := steps.Begin(current); err != nil {
		return outcome, err
	}
	outcome.Provisioned = true
	err := r.host.Launch(ctx, release, *outcome.Artifact, archive, func(next string) error {
		if err := steps.Complete(current); err != nil {
			return err
		}
		current = next
		return steps.Begin(current)
	})
	if err != nil {
		return outcome, classify(err)
	}
	if err := steps.Complete(current); err != nil {
		return outcome, err
	}
	outcome.Live = true
	return outcome, nil
}

// Release deletes the uploaded source, which is never needed after a build.
// Unless the deployment went live, it also removes the artifact, and the host
// is told either way.
func (r *Runner) Release(ctx context.Context, work deployment.Work, outcome deployment.Outcome, kept bool) {
	if work.Simulated {
		r.simulation.Release(ctx, work, outcome, kept)
		return
	}
	if work.Source != nil {
		r.remove(ctx, r.sources, *work.Source, "source", work.DeploymentID)
	}
	if outcome.Provisioned {
		r.host.Settle(ctx, rt.Release{ApplicationID: work.ApplicationID, DeploymentID: work.DeploymentID}, kept)
	}
	if kept && r.onLive != nil {
		r.onLive()
	}
	if outcome.Artifact != nil && !kept {
		r.remove(ctx, r.artifacts, *outcome.Artifact, "artifact", work.DeploymentID)
	}
}

func (r *Runner) remove(ctx context.Context, store *artifact.Store, blob artifact.Descriptor, kind, deploymentID string) {
	if err := store.Delete(ctx, blob); err != nil && !errors.Is(err, artifact.ErrMissing) {
		// The startup sweep reclaims anything left here.
		r.logger.Error("build cleanup failed", "kind", kind, "deployment_id", deploymentID)
	}
}

// classify gives failures from loading, building, storing and launching their
// code. Anything else, including progress persistence errors and cancellation,
// passes through for the manager to map.
func classify(err error) error {
	var failure *build.Failure
	var launch *rt.LaunchError
	switch {
	case errors.As(err, &failure):
		return &deployment.Failure{Code: failure.Code, Err: err}
	case errors.As(err, &launch):
		return &deployment.Failure{Code: launch.Code, Err: err}
	case errors.Is(err, artifact.ErrMissing), errors.Is(err, artifact.ErrCorrupt):
		return &deployment.Failure{Code: "source_unavailable", Err: err}
	case errors.Is(err, artifact.ErrStorage):
		return &deployment.Failure{Code: artifact.ErrStorage.Error(), Err: err}
	}
	return err
}
