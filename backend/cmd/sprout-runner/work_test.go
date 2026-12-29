package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/apiclient"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	"github.com/priyanshjhaa/Sprout/backend/internal/buildqueue"
	"github.com/priyanshjhaa/Sprout/backend/internal/httpapi"
	"github.com/priyanshjhaa/Sprout/backend/internal/runner"
)

type knownRunner struct{ revoked atomic.Bool }

func (k *knownRunner) Authenticate(_ context.Context, token string) (runner.Identity, error) {
	if k.revoked.Load() || token != goodToken {
		return runner.Identity{}, runner.ErrUnauthenticated
	}
	return runner.Identity{ID: "r1", Name: "vps-1"}, nil
}

type noRecord struct{}

func (noRecord) AssignRunner(context.Context, string, string) error { return nil }

type buildFunc func(ctx context.Context, job build.Job, inspected func(string) error) (build.Output, error)

func (f buildFunc) Build(ctx context.Context, job build.Job, inspected func(string) error) (build.Output, error) {
	return f(ctx, job, inspected)
}

// office is the API side for real: its routes and its queue. flaky, while
// positive, makes that many requests fail first.
type office struct {
	queue   *buildqueue.Queue
	runners *knownRunner
	flaky   atomic.Int32
	server  *httptest.Server
}

func newOffice(t *testing.T) *office {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	shutdown, stop := context.WithCancel(context.Background())
	o := &office{queue: buildqueue.New(noRecord{}), runners: &knownRunner{}}
	router := httpapi.NewRouter(logger, httpapi.AlwaysReady)
	httpapi.RegisterRunnerRoutes(router, o.runners, o.queue, logger, shutdown)
	o.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o.flaky.Add(-1) >= 0 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { stop(); o.server.Close() })
	return o
}

// work starts a runner and returns how to stop it and what run returned.
func (o *office) work(t *testing.T, does buildFunc) (stop func(), ended <-chan error) {
	t.Helper()
	client, err := apiclient.New(o.server.URL, goodToken, userAgent)
	if err != nil {
		t.Fatal(err)
	}
	w := &worker{client: client, builder: does, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), heartbeat: 20 * time.Millisecond, pause: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- w.run(ctx) }()
	t.Cleanup(cancel)
	return cancel, result
}

func (o *office) build(ctx context.Context) (build.Output, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return o.queue.Build(ctx, build.Job{ID: "b1", Source: []byte("source")}, func(string) error { return nil })
}

func succeed(_ context.Context, job build.Job, inspected func(string) error) (build.Output, error) {
	if err := inspected("node"); err != nil {
		return build.Output{}, err
	}
	return build.Output{Runtime: "node", Archive: append([]byte("built from "), job.Source...)}, nil
}

func failedWith(err error, code string) bool {
	var failure *build.Failure
	return errors.As(err, &failure) && failure.Code == code
}

func TestRunnerBuildsWhatItIsGiven(t *testing.T) {
	o := newOffice(t)
	stop, ended := o.work(t, succeed)
	o.flaky.Store(4) // a bad connection is retried, not reported
	for range 3 {
		output, err := o.build(t.Context())
		if err != nil || output.Runtime != "node" || string(output.Archive) != "built from source" {
			t.Fatalf("%+v, %v", output, err)
		}
	}
	stop()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

func TestRunnerReportsFailures(t *testing.T) {
	for want, err := range map[string]error{
		"node_build_failed": &build.Failure{Code: "node_build_failed"},
		"build_failed":      errors.New("/home/runner/secret path"),
	} {
		o := newOffice(t)
		o.work(t, func(context.Context, build.Job, func(string) error) (build.Output, error) { return build.Output{}, err })
		if _, got := o.build(t.Context()); !failedWith(got, want) {
			t.Errorf("got %v, want %s", got, want)
		}
	}
}

// waitForever is a build that only ends by being stopped.
func waitForever(started, stopped chan struct{}) buildFunc {
	return func(ctx context.Context, _ build.Job, inspected func(string) error) (build.Output, error) {
		_ = inspected("node")
		close(started)
		<-ctx.Done()
		close(stopped)
		return build.Output{}, ctx.Err()
	}
}

func soon(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func TestCancellingADeploymentStopsTheBuildOnTheRunner(t *testing.T) {
	o := newOffice(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	o.work(t, waitForever(started, stopped))
	ctx, cancel := context.WithCancel(t.Context())
	go func() { _, _ = o.build(ctx) }()
	soon(t, "the build", started)
	cancel()
	soon(t, "stopping the build", stopped)
}

func TestStoppingTheRunnerReportsItsBuildAtOnce(t *testing.T) {
	o := newOffice(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	stop, ended := o.work(t, waitForever(started, stopped))
	result := make(chan error, 1)
	go func() { _, err := o.build(t.Context()); result <- err }()
	soon(t, "the build", started)
	stop()
	if err := <-result; !failedWith(err, "runner_stopped") {
		t.Fatalf("Sprout heard %v", err)
	}
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

func TestARevokedRunnerStopsItsBuildAndItself(t *testing.T) {
	o := newOffice(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	_, ended := o.work(t, waitForever(started, stopped))
	go func() { _, _ = o.build(t.Context()) }()
	soon(t, "the build", started)
	o.runners.revoked.Store(true)
	soon(t, "stopping the build", stopped)
	select {
	case err := <-ended:
		if !errors.Is(err, errRefused) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the runner kept going")
	}
}

func TestLeaseTimeMatchesServer(t *testing.T) {
	if leaseTime != buildqueue.Lease || heartbeatEvery*3 > leaseTime {
		t.Fatalf("runner assumes %s with a heartbeat every %s, the server uses %s", leaseTime, heartbeatEvery, buildqueue.Lease)
	}
}

func TestWorkRefusesBadConfiguration(t *testing.T) {
	token := tokenFile(t, goodToken, 0o600)
	for name, tc := range map[string]struct{ key, value, want string }{
		"unknown runtime":  {"SPROUT_CONTAINER_RUNTIME", "docker", "runsc or runc"},
		"no package cache": {"SPROUT_PACKAGE_CACHE_DIR", "", "SPROUT_PACKAGE_CACHE_DIR"},
	} {
		env := map[string]string{"SPROUT_API_URL": "http://127.0.0.1:1", "SPROUT_RUNNER_TOKEN_FILE": token, tc.key: tc.value}
		var out, errs strings.Builder
		if code := run(t.Context(), []string{"work"}, func(key string) string { return env[key] }, &out, &errs); code != 2 || !strings.Contains(errs.String(), tc.want) {
			t.Errorf("%s: code %d, %q", name, code, errs.String())
		}
	}
}
