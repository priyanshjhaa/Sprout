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
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
)

const (
	// buildsAtOnce matches the number of builds the API works on at a time.
	buildsAtOnce = 2
	// claimTimeout outlasts the 25 seconds the API holds a request for work.
	claimTimeout = 40 * time.Second
	// transferTimeout matches the API's limit for one download or upload.
	transferTimeout = 2 * time.Minute
	// heartbeatEvery is well inside the lease, so a few may be lost, and
	// short enough that a cancelled build stops soon.
	heartbeatEvery = 10 * time.Second
	// leaseTime mirrors buildqueue.Lease; a test keeps them equal.
	leaseTime = time.Minute
)

var (
	errRefused = errors.New("Sprout refused this runner's token: it is wrong or was revoked")
	errNotOurs = errors.New("the build is no longer this runner's")
)

type builder interface {
	Build(ctx context.Context, job build.Job, inspected func(runtime string) error) (build.Output, error)
}

type worker struct {
	client    *apiclient.Client
	builder   builder
	logger    *slog.Logger
	heartbeat time.Duration
	pause     time.Duration // the first wait after a failure; later ones grow
}

// run asks for builds and does them until ctx ends (nil) or Sprout refuses the
// token (errRefused). Builds in progress are stopped and reported first.
func (w *worker) run(ctx context.Context) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var loops sync.WaitGroup
	for range buildsAtOnce {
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
		id, err := w.client.ClaimBuild(asking)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case refused(err):
			return errRefused
		case err != nil:
			w.logger.Warn("cannot ask Sprout for work; will try again", "error", err.Error())
			w.wait(ctx, failures)
			failures++
		default:
			failures = 0
			if id != "" {
				w.build(ctx, id)
			}
		}
	}
	return nil
}

// build does one build. Nothing it returns matters to the loop: every outcome
// is either reported to Sprout or learned by Sprout when the lease runs out.
func (w *worker) build(ctx context.Context, id string) {
	logger := w.logger.With("build", id)
	logger.Info("build started")
	held, letGo := context.WithCancelCause(ctx)
	var beating sync.WaitGroup
	defer beating.Wait()
	defer letGo(nil)
	beating.Go(func() { w.beat(held, id, letGo) })

	var output build.Output
	var archive []byte
	err := w.persist(held, transferTimeout, func(ctx context.Context) (err error) {
		archive, err = w.client.BuildSource(ctx, id, source.MaxArchiveBytes)
		return err
	})
	if err == nil {
		output, err = w.builder.Build(held, build.Job{ID: id, Source: archive}, func(runtime string) error {
			return w.persist(held, requestTimeout, func(ctx context.Context) error {
				return w.client.BuildInspected(ctx, id, runtime)
			})
		})
	}
	if err == nil {
		err = w.persist(held, transferTimeout, func(ctx context.Context) error {
			return w.client.BuildRelease(ctx, id, output.Archive)
		})
	}

	var failure *build.Failure
	var apiErr *apiclient.Error
	switch {
	case err == nil:
		logger.Info("build finished", "runtime", output.Runtime, "bytes", len(output.Archive))
	case ctx.Err() != nil:
		// This runner is stopping. Say so now, rather than leaving the person
		// who deployed to wait for the lease to run out.
		logger.Warn("build stopped because the runner is stopping")
		farewell, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = w.client.BuildFailed(farewell, id, "runner_stopped")
	case held.Err() != nil, errors.As(err, &apiErr):
		logger.Warn("build dropped: Sprout ended it or cannot be reached")
	default:
		code := "build_failed"
		if errors.As(err, &failure) {
			code = failure.Code
		}
		logger.Info("build failed", "code", code)
		if err := w.persist(held, requestTimeout, func(ctx context.Context) error {
			return w.client.BuildFailed(ctx, id, code)
		}); err != nil {
			logger.Warn("could not report the failed build")
		}
	}
}

// beat keeps the lease alive and lets go of the build once it is lost: Sprout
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
		err := w.client.BuildHeartbeat(request, id)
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
		w.wait(ctx, failures)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// wait pauses longer after each failure, up to 32 times the first pause. The
// random part keeps many runners from returning at the same moment.
func (w *worker) wait(ctx context.Context, failures int) {
	pause := w.pause << min(failures, 5)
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
