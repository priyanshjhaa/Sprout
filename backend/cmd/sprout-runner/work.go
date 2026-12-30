package main

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/apiclient"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	"github.com/priyanshjhaa/Sprout/backend/internal/jobqueue"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
)

const (
	// jobsAtOnce matches the number of deployments the API works on at a time.
	jobsAtOnce = 2
	// claimTimeout outlasts the 25 seconds the API holds a request for work.
	claimTimeout = 40 * time.Second
	// transferTimeout matches the API's limit for one download or upload.
	transferTimeout = 2 * time.Minute
	// heartbeatEvery is well inside the lease, so a few may be lost, and
	// short enough that a cancelled job stops soon.
	heartbeatEvery = 10 * time.Second
	// leaseTime mirrors jobqueue.Lease; a test keeps them equal.
	leaseTime = time.Minute
)

var (
	errRefused = errors.New("Sprout refused this runner's token: it is wrong or was revoked")
	errNotOurs = errors.New("the job is no longer this runner's")
)

type builder interface {
	Build(ctx context.Context, job build.Job, inspected func(runtime string) error) (build.Output, error)
}

type worker struct {
	client    *apiclient.Client
	builder   builder
	driver    rt.Driver
	healthy   rt.HealthCheck
	store     *releaseStore
	wishes    *wishes
	logger    *slog.Logger
	heartbeat time.Duration
	pause     time.Duration // the first wait after a failure; later ones grow
}

// run asks for jobs and does them until ctx ends (nil) or Sprout refuses the
// token (errRefused). Jobs in progress are stopped and reported first.
func (w *worker) run(ctx context.Context) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var loops sync.WaitGroup
	for range jobsAtOnce {
		loops.Go(func() {
			if err := w.loop(ctx); err != nil {
				stop(err)
			}
		})
	}
	loops.Wait()
	if errors.Is(context.Cause(ctx), errRefused) {
		return errRefused
	}
	return nil
}

func (w *worker) loop(ctx context.Context) error {
	failures := 0
	for ctx.Err() == nil {
		asking, cancel := context.WithTimeout(ctx, claimTimeout)
		job, err := w.client.ClaimJob(asking)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case refused(err):
			return errRefused
		case err != nil:
			w.logger.Warn("cannot ask Sprout for work; will try again", "error", err.Error())
			backoff(ctx, w.pause, failures)
			failures++
		default:
			failures = 0
			if job != nil {
				w.do(ctx, job)
			}
		}
	}
	return nil
}

// do does one job. Nothing it returns matters to the loop: every outcome is
// either reported to Sprout or learned by Sprout when the lease runs out.
func (w *worker) do(ctx context.Context, job *jobqueue.Job) {
	logger := w.logger.With("job", job.ID)
	logger.Info("job started")
	held, letGo := context.WithCancelCause(ctx)
	var beating sync.WaitGroup
	defer beating.Wait()
	defer letGo(nil)
	beating.Go(func() { w.beat(held, job.ID, letGo) })

	var err error
	switch job.Kind {
	case jobqueue.KindBuild:
		err = w.build(held, job.ID)
	case jobqueue.KindLaunch:
		err = w.launch(held, job.ID, *job.Launch, logger)
	default:
		err = &build.Failure{Code: "runner_outdated"}
	}

	var apiErr *apiclient.Error
	switch {
	case err == nil:
		logger.Info("job finished")
	case ctx.Err() != nil:
		// This runner is stopping. Say so now, rather than leaving the person
		// who deployed to wait for the lease to run out.
		logger.Warn("job stopped because the runner is stopping")
		farewell, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = w.client.JobFailed(farewell, job.ID, "runner_stopped")
	case held.Err() != nil, errors.As(err, &apiErr):
		logger.Warn("job dropped: Sprout ended it or cannot be reached")
	default:
		code := failureCode(err, job.Kind)
		logger.Info("job failed", "code", code)
		if err := w.persist(held, requestTimeout, func(ctx context.Context) error {
			return w.client.JobFailed(ctx, job.ID, code)
		}); err != nil {
			logger.Warn("could not report the failed job")
		}
	}
}

// failureCode never passes on a raw error, which could name this machine's
// files.
func failureCode(err error, kind string) string {
	var failed *build.Failure
	var launch *rt.LaunchError
	switch {
	case errors.As(err, &failed):
		return failed.Code
	case errors.As(err, &launch):
		return launch.Code
	case kind == jobqueue.KindLaunch:
		return "provision_failed"
	}
	return "build_failed"
}

func (w *worker) input(ctx context.Context, id string, limit int64) (archive []byte, err error) {
	err = w.persist(ctx, transferTimeout, func(ctx context.Context) (err error) {
		archive, err = w.client.JobInput(ctx, id, limit)
		return err
	})
	return archive, err
}

func (w *worker) build(ctx context.Context, id string) error {
	archive, err := w.input(ctx, id, source.MaxArchiveBytes)
	if err != nil {
		return err
	}
	output, err := w.builder.Build(ctx, build.Job{ID: id, Source: archive}, func(runtime string) error {
		return w.persist(ctx, requestTimeout, func(ctx context.Context) error {
			return w.client.BuildInspected(ctx, id, runtime)
		})
	})
	if err != nil {
		return err
	}
	// This runner will probably be asked to launch it, so keep a copy. Failing
	// to only means downloading it again.
	_ = w.store.save(output.Archive, digest(output.Archive))
	return w.persist(ctx, transferTimeout, func(ctx context.Context) error {
		return w.client.BuildRelease(ctx, id, output.Archive)
	})
}

// launch starts a release for the first time. It serves nobody yet: visitors
// follow the wish list, which changes only after Sprout hears it is healthy.
func (w *worker) launch(ctx context.Context, id string, wanted jobqueue.Launch, logger *slog.Logger) error {
	archive, have := w.store.held(wanted.SHA256)
	if !have {
		var err error
		if archive, err = w.input(ctx, id, source.MaxArtifactBytes); err != nil {
			return err
		}
		if err := w.store.save(archive, wanted.SHA256); err != nil {
			return err
		}
	}
	release := rt.Release{ApplicationID: wanted.ApplicationID, DeploymentID: wanted.DeploymentID, Runtime: wanted.Runtime}
	w.wishes.launching(release.DeploymentID)
	// From here on, whatever is not on the wish list in time is cleaned up.
	defer w.wishes.launched(release.DeploymentID)
	err := rt.Launch(ctx, w.driver, w.healthy, release, archive, func(stage string) error {
		return w.persist(ctx, requestTimeout, func(ctx context.Context) error {
			return w.client.LaunchStage(ctx, id, stage)
		})
	})
	if err != nil {
		if rt.Discard(ctx, w.driver, release) != nil {
			logger.Error("could not remove the failed release now; the next cleanup will")
		}
		return err
	}
	// If this fails, Sprout may still have heard it. The wish list will tell.
	return w.persist(ctx, requestTimeout, func(ctx context.Context) error {
		return w.client.LaunchLive(ctx, id)
	})
}

// beat keeps the lease alive and lets go of the job once it is lost: Sprout
// said so, or has been unreachable for so long that it must have given up.
func (w *worker) beat(ctx context.Context, id string, letGo context.CancelCauseFunc) {
	ticker := time.NewTicker(w.heartbeat)
	defer ticker.Stop()
	for last := time.Now(); ; {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		request, cancel := context.WithTimeout(ctx, w.heartbeat)
		sent := time.Now()
		err := w.client.JobHeartbeat(request, id)
		cancel()
		switch {
		case err == nil:
			last = sent
		case permanent(err) || time.Since(last) > leaseTime:
			letGo(errNotOurs)
			return
		}
	}
}

// persist repeats a call until it works, Sprout gives a final no, or ctx ends.
// Every runner call may be repeated safely.
func (w *worker) persist(ctx context.Context, limit time.Duration, call func(context.Context) error) error {
	for failures := 0; ; failures++ {
		attempt, cancel := context.WithTimeout(ctx, limit)
		err := call(attempt)
		cancel()
		if err == nil || permanent(err) {
			return err
		}
		backoff(ctx, w.pause, failures)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// backoff pauses longer after each failure, up to 32 times the first pause. The
// random part keeps many runners from returning at the same moment.
func backoff(ctx context.Context, first time.Duration, failures int) {
	pause := first << min(failures, 5)
	timer := time.NewTimer(pause/2 + rand.N(pause/2+1))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func refused(err error) bool { return apiclient.HasCode(err, "runner_unauthenticated") }

// permanent reports whether asking again would get the same answer.
func permanent(err error) bool {
	var apiErr *apiclient.Error
	return errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500
}
