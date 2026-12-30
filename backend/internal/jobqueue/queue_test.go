package jobqueue

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
)

type assignments struct {
	made []string
	err  error
}

func (a *assignments) AssignRunner(_ context.Context, id, runner string) error {
	a.made = append(a.made, id+" to "+runner)
	return a.err
}

type result struct {
	output build.Output
	err    error
}

// start queues the build of deployment "b1" and returns its eventual result and the kinds
// reported through inspected.
func start(ctx context.Context, q *Queue) (<-chan result, *[]string) {
	results, kinds := make(chan result, 1), &[]string{}
	go func() {
		output, err := q.Build(ctx, build.Job{ID: "b1", Source: []byte("source")}, func(kind string) error {
			*kinds = append(*kinds, kind)
			return nil
		})
		results <- result{output, err}
	}()
	return results, kinds
}

func claim(t *testing.T, q *Queue, runner string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if job, err := q.Claim(ctx, runner); err != nil || job.ID != "build-b1" {
		t.Fatalf("%s claimed %q, %v", runner, job.ID, err)
	}
}

func want(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func code(err error) string {
	var failure *build.Failure
	errors.As(err, &failure)
	if failure == nil {
		return ""
	}
	return failure.Code
}

func TestARunnerDoesABuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, recorder := t.Context(), &assignments{}
		q := New(recorder)
		results, kinds := start(ctx, q)
		claim(t, q, "r1")
		if source, err := q.Input(ctx, "r1", "build-b1"); err != nil || string(source) != "source" {
			t.Fatalf("source %q, %v", source, err)
		}
		// A release before the source was inspected would skip a stage.
		want(t, q.Release(ctx, "r1", "build-b1", []byte("early")), ErrInvalid)
		want(t, q.Inspected(ctx, "r1", "build-b1", "php"), ErrInvalid)
		want(t, q.Inspected(ctx, "r1", "build-b1", ""), ErrInvalid)
		want(t, q.Inspected(ctx, "r1", "build-b1", "node"), nil)
		want(t, q.Inspected(ctx, "r1", "build-b1", "node"), nil) // a retry
		want(t, q.Inspected(ctx, "r1", "build-b1", "static"), ErrInvalid)
		want(t, q.Release(ctx, "r1", "build-b1", nil), ErrInvalid)
		want(t, q.Release(ctx, "r1", "build-b1", []byte("release")), nil)
		got := <-results
		if got.err != nil || got.output.Runtime != "node" || string(got.output.Archive) != "release" {
			t.Fatalf("%+v", got)
		}
		if len(*kinds) != 1 || len(recorder.made) != 1 || recorder.made[0] != "b1 to r1" {
			t.Fatalf("inspected %v, assigned %v", *kinds, recorder.made)
		}
		// The runner missed the answer and sends its release again.
		want(t, q.Release(ctx, "r1", "build-b1", []byte("release")), ErrGone)
	})
}

func TestABuildIsInvisibleToOtherRunners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		q := New(&assignments{})
		results, _ := start(ctx, q)
		claim(t, q, "r1")
		if source, err := q.Input(ctx, "r2", "build-b1"); source != nil || !errors.Is(err, ErrGone) {
			t.Fatalf("another runner read the source: %q, %v", source, err)
		}
		want(t, q.Heartbeat(ctx, "r2", "build-b1"), ErrGone)
		want(t, q.Inspected(ctx, "r2", "build-b1", "node"), ErrGone)
		want(t, q.Release(ctx, "r2", "build-b1", []byte("evil")), ErrGone)
		want(t, q.Fail(ctx, "r2", "build-b1", "x"), ErrGone)
		want(t, q.Heartbeat(ctx, "r1", "unknown"), ErrGone)
		cancel()
		want(t, (<-results).err, context.Canceled)
	})
}

func TestHeartbeatsKeepALeaseAndSilenceEndsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		q := New(&assignments{})
		results, _ := start(ctx, q)
		claim(t, q, "r1")
		for range 10 {
			time.Sleep(Lease - time.Second)
			want(t, q.Heartbeat(ctx, "r1", "build-b1"), nil)
		}
		silent := time.Now()
		if got := <-results; code(got.err) != "runner_lost" || time.Since(silent) != Lease {
			t.Fatalf("%v after %s", got.err, time.Since(silent))
		}
		want(t, q.Heartbeat(ctx, "r1", "build-b1"), ErrGone)
	})
}

// The answer to a claim can be lost on the way. The runner then never speaks
// about the build, and another one may safely have it.
func TestABuildNobodyStartedIsOfferedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, recorder := t.Context(), &assignments{}
		q := New(recorder)
		results, _ := start(ctx, q)
		claim(t, q, "r1")
		time.Sleep(Lease + time.Second)
		claim(t, q, "r2")
		want(t, q.Heartbeat(ctx, "r1", "build-b1"), ErrGone)
		want(t, q.Fail(ctx, "r2", "build-b1", "node_build_failed"), nil)
		if got := <-results; code(got.err) != "node_build_failed" || len(recorder.made) != 2 {
			t.Fatalf("%v, assigned %v", got.err, recorder.made)
		}
	})
}

func TestCancellingEndsTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		q := New(&assignments{})
		results, _ := start(ctx, q)
		claim(t, q, "r1")
		cancel()
		want(t, (<-results).err, context.Canceled)
		want(t, q.Heartbeat(t.Context(), "r1", "build-b1"), ErrGone)
	})
}

func TestNoRunner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		results, _ := start(t.Context(), New(&assignments{}))
		if got := <-results; code(got.err) != "runner_unavailable" || time.Since(started) != Patience {
			t.Fatalf("%v after %s", got.err, time.Since(started))
		}
	})
}

// A runner that is only busy is not a missing runner.
func TestABusyRunnerKeepsWaitingBuildsAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		q := New(&assignments{})
		results, _ := start(ctx, q)
		for range 10 {
			time.Sleep(Patience / 2)
			_ = q.Heartbeat(ctx, "r1", "another build")
		}
		select {
		case got := <-results:
			t.Fatalf("gave up on a busy runner: %v", got.err)
		default:
		}
		claim(t, q, "r1")
		want(t, q.Fail(ctx, "r1", "build-b1", "x_y"), nil)
		<-results
	})
}

func TestClaimSaysNoneAndNeverStrandsABuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := New(&assignments{})
		waiting, cancel := context.WithTimeout(t.Context(), time.Second)
		_, err := q.Claim(waiting, "r1")
		cancel()
		want(t, err, ErrNone)
		// A runner that has hung up must never be left holding the build,
		// whichever way select happens to choose.
		results, _ := start(t.Context(), q)
		synctest.Wait()
		for range 50 {
			_, err = q.Claim(waiting, "r1")
			want(t, err, ErrNone)
		}
		claim(t, q, "r2")
		want(t, q.Fail(t.Context(), "r2", "build-b1", "x_y"), nil)
		<-results
	})
}

func TestProgressThatCannotBeSavedEndsTheBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := New(&assignments{err: errors.New("database down")})
		results, _ := start(t.Context(), q)
		claim(t, q, "r1")
		if got := <-results; code(got.err) != "progress_unavailable" {
			t.Fatal(got.err)
		}
		broken := errors.New("stage not saved")
		q = New(&assignments{})
		failed := make(chan error, 1)
		go func() {
			_, err := q.Build(t.Context(), build.Job{ID: "b1"}, func(string) error { return broken })
			failed <- err
		}()
		claim(t, q, "r1")
		want(t, q.Inspected(t.Context(), "r1", "build-b1", "node"), ErrGone)
		want(t, <-failed, broken)
	})
}

func TestARunnerLaunchesARelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		q := New(&assignments{err: errors.New("a launch must not change who built it")})
		var stages []string
		result := make(chan error, 1)
		launch := func() {
			result <- q.Launch(ctx, rt.Release{ApplicationID: "a1", DeploymentID: "d1", Runtime: "node"}, artifact.Descriptor{SHA256: "abc"}, []byte("release"), func(stage string) error {
				stages = append(stages, stage)
				return nil
			})
		}
		go launch()
		job, err := q.Claim(ctx, "r1")
		if err != nil || job.Kind != KindLaunch || *job.Launch != (Launch{ApplicationID: "a1", DeploymentID: "d1", Runtime: "node", SHA256: "abc"}) {
			t.Fatalf("%+v, %v", job, err)
		}
		if input, err := q.Input(ctx, "r1", job.ID); err != nil || string(input) != "release" {
			t.Fatalf("%q, %v", input, err)
		}
		// Nothing may be called live without having passed every stage.
		want(t, q.Live(ctx, "r1", job.ID), ErrInvalid)
		want(t, q.Stage(ctx, "r1", job.ID, "health_check"), ErrInvalid)
		want(t, q.Release(ctx, "r1", job.ID, []byte("x")), ErrInvalid) // not a build
		want(t, q.Stage(ctx, "r1", job.ID, "release"), nil)
		want(t, q.Stage(ctx, "r1", job.ID, "release"), nil) // a retry
		want(t, q.Stage(ctx, "r1", job.ID, "health_check"), nil)
		want(t, q.Stage(ctx, "r1", job.ID, "release"), ErrInvalid)
		want(t, q.Live(ctx, "r2", job.ID), ErrGone)
		want(t, q.Live(ctx, "r1", job.ID), nil)
		want(t, <-result, nil)
		if len(stages) != 2 || stages[0] != "release" || stages[1] != "health_check" {
			t.Fatalf("stages %v", stages)
		}
		go launch()
		job, _ = q.Claim(ctx, "r1")
		want(t, q.Fail(ctx, "r1", job.ID, "health_check_failed"), nil)
		if err := <-result; code(err) != "health_check_failed" {
			t.Fatal(err)
		}
	})
}
