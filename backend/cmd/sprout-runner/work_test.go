package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/apiclient"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	"github.com/priyanshjhaa/Sprout/backend/internal/httpapi"
	"github.com/priyanshjhaa/Sprout/backend/internal/jobqueue"
	"github.com/priyanshjhaa/Sprout/backend/internal/runner"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/wishlist"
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

// fakeHost is a runtime driver whose apps are all one real test server.
type fakeHost struct {
	mu       sync.Mutex
	endpoint string
	startErr error
	files    map[string]bool // by deployment ID
	running  map[string]bool
}

func (h *fakeHost) change(change func()) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	change()
	return nil
}
func (h *fakeHost) has(set *map[string]bool, id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return (*set)[id]
}
func (h *fakeHost) Prepare(_ context.Context, r rt.Release, _ []byte) error {
	return h.change(func() { h.files[r.DeploymentID] = true })
}
func (h *fakeHost) Start(_ context.Context, r rt.Release) (rt.Instance, error) {
	if h.startErr != nil {
		return rt.Instance{}, h.startErr
	}
	return rt.Instance{Release: r, Endpoint: h.endpoint}, h.change(func() { h.running[r.DeploymentID] = true })
}
func (h *fakeHost) Endpoint(_ context.Context, r rt.Release) (string, error) {
	if !h.has(&h.running, r.DeploymentID) {
		return "", rt.ErrNotRunning
	}
	return h.endpoint, nil
}
func (h *fakeHost) Stop(_ context.Context, r rt.Release) error {
	return h.change(func() { delete(h.running, r.DeploymentID) })
}
func (h *fakeHost) Destroy(_ context.Context, r rt.Release) error {
	return h.change(func() { delete(h.running, r.DeploymentID); delete(h.files, r.DeploymentID) })
}
func (h *fakeHost) List(context.Context) (rt.Inventory, error) {
	var inventory rt.Inventory
	return inventory, h.change(func() {
		for id := range h.running {
			inventory.Containers = append(inventory.Containers, rt.Release{ApplicationID: "a1", DeploymentID: id})
		}
		for id := range h.files {
			inventory.Releases = append(inventory.Releases, rt.Release{ApplicationID: "a1", DeploymentID: id})
		}
	})
}

// office is the API side for real: its routes, queue and wish list. flaky,
// while positive, makes that many requests fail first.
type office struct {
	queue   *jobqueue.Queue
	runners *knownRunner
	flaky   atomic.Int32
	server  *httptest.Server

	mu       sync.Mutex
	apps     []wishlist.App
	releases map[string][]byte // by artifact ID
	feed     *wishlist.Feed
}

func newOffice(t *testing.T) *office {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	shutdown, stop := context.WithCancel(context.Background())
	o := &office{queue: jobqueue.New(noRecord{}), runners: &knownRunner{}, releases: map[string][]byte{}}
	o.feed = wishlist.NewFeed(func(context.Context) ([]wishlist.App, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		return slices.Clone(o.apps), nil
	})
	router := httpapi.NewRouter(logger, httpapi.AlwaysReady)
	httpapi.RegisterRunnerRoutes(router, o.runners, &httpapi.RunnerWork{Jobs: o.queue, Wishes: o.feed.Next, Release: func(_ context.Context, id string) ([]byte, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.releases[id], nil
	}}, logger, shutdown)
	o.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o.flaky.Add(-1) >= 0 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { stop(); o.server.CloseClientConnections(); o.server.Close() })
	return o
}

// wish replaces the list of apps.
func (o *office) wish(apps ...wishlist.App) {
	o.mu.Lock()
	o.apps = apps
	o.mu.Unlock()
	o.feed.Changed()
}

func (o *office) client(t *testing.T) *apiclient.Client {
	t.Helper()
	client, err := apiclient.New(o.server.URL, goodToken, userAgent)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func (o *office) wishes(t *testing.T, directory string) *wishes {
	client := o.client(t)
	store := &releaseStore{directory: directory, fetch: func(ctx context.Context, id string) ([]byte, error) {
		return client.LiveRelease(ctx, id, 1<<20)
	}}
	return newWishes(client, store, filepath.Join(directory, "apps.json"), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Millisecond)
}

func (o *office) worker(t *testing.T, does buildFunc) *worker {
	wishes := o.wishes(t, t.TempDir())
	return &worker{client: o.client(t), builder: does, store: wishes.store, wishes: wishes, driver: &fakeHost{files: map[string]bool{}, running: map[string]bool{}},
		healthy: func(context.Context, string) error { return nil }, logger: wishes.logger, heartbeat: 20 * time.Millisecond, pause: time.Millisecond}
}

// work starts a runner and returns how to stop it and what run returned.
func (o *office) work(t *testing.T, does buildFunc) (stop func(), ended <-chan error) {
	t.Helper()
	return start(t, o.worker(t, does).run)
}

func start(t *testing.T, run func(context.Context) error) (stop func(), ended <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() { defer close(done); result <- run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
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
	if leaseTime != jobqueue.Lease || heartbeatEvery*3 > leaseTime {
		t.Fatalf("runner assumes %s with a heartbeat every %s, the server uses %s", leaseTime, heartbeatEvery, jobqueue.Lease)
	}
}

func TestWorkRefusesBadConfiguration(t *testing.T) {
	token := tokenFile(t, goodToken, 0o600)
	private, shared := t.TempDir(), t.TempDir()
	if err := errors.Join(os.Chmod(private, 0o700), os.Chmod(shared, 0o755)); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ key, value, want string }{
		"unknown runtime":  {"SPROUT_CONTAINER_RUNTIME", "docker", "runsc or runc"},
		"unknown network":  {"SPROUT_APP_NETWORK", "closed", "web-only or open"},
		"no directory":     {"SPROUT_RUNNER_DIR", "", "SPROUT_RUNNER_DIR"},
		"shared directory": {"SPROUT_RUNNER_DIR", shared, "private"},
	} {
		env := map[string]string{"SPROUT_API_URL": "http://127.0.0.1:1", "SPROUT_RUNNER_TOKEN_FILE": token, "SPROUT_RUNNER_DIR": private}
		env[tc.key] = tc.value
		var out, errs strings.Builder
		if code := run(t.Context(), []string{"work"}, func(key string) string { return env[key] }, &out, &errs); code != 2 || !strings.Contains(errs.String(), tc.want) {
			t.Errorf("%s: code %d, %q", name, code, errs.String())
		}
	}
	safe, err := loadSettings(func(key string) string { return map[string]string{"SPROUT_RUNNER_DIR": private}[key] })
	if err != nil || safe.runtime != "runsc" || safe.network != "web-only" {
		t.Fatalf("defaults must be the safe ones: %+v, %v", safe, err)
	}
}
