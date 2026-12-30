package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/priyanshjhaa/Sprout/backend/internal/deployment"
	"github.com/priyanshjhaa/Sprout/backend/internal/jobqueue"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
	"github.com/priyanshjhaa/Sprout/backend/internal/wishlist"
)

type stubJobs struct {
	claim    func(context.Context) (jobqueue.Job, error)
	err      error
	reported string
}

func (s *stubJobs) Claim(ctx context.Context, _ string) (jobqueue.Job, error) { return s.claim(ctx) }
func (s *stubJobs) record(parts ...string) error {
	s.reported = strings.Join(parts, " ")
	return s.err
}
func (s *stubJobs) Heartbeat(_ context.Context, runner, id string) error {
	return s.record("alive", runner, id)
}
func (s *stubJobs) Input(_ context.Context, runner, id string) ([]byte, error) {
	return []byte("the source"), s.record("input", runner, id)
}
func (s *stubJobs) Inspected(_ context.Context, runner, id, runtime string) error {
	return s.record("inspected", runner, id, runtime)
}
func (s *stubJobs) Release(_ context.Context, runner, id string, archive []byte) error {
	return s.record("release", runner, id, string(archive))
}
func (s *stubJobs) Stage(_ context.Context, runner, id, stage string) error {
	return s.record("stage", runner, id, stage)
}
func (s *stubJobs) Live(_ context.Context, runner, id string) error {
	return s.record("live", runner, id)
}
func (s *stubJobs) Fail(_ context.Context, runner, id, code string) error {
	return s.record("failed", runner, id, code)
}

// Version "v1" is current; asking with it waits for a change that never comes.
func testWishes(ctx context.Context, have string) (wishlist.List, error) {
	switch have {
	case "v1":
		<-ctx.Done()
		return wishlist.List{}, wishlist.ErrUnchanged
	case "broken":
		return wishlist.List{}, errors.New("secret detail")
	}
	return wishlist.List{Version: "v1", Apps: []wishlist.App{{Application: "shop"}}}, nil
}

func testRelease(_ context.Context, id string) ([]byte, error) {
	if id != "live" {
		return nil, deployment.ErrNotFound
	}
	return []byte("a live release"), nil
}

// A real server with ordinary requests limited to a moment, so anything that
// needs longer has to have asked for it.
func runnerServer(t *testing.T, jobs RunnerJobs, shutdown context.Context, hold time.Duration) *httptest.Server {
	t.Helper()
	router := NewRouter(discardLogger(), AlwaysReady)
	router.Route("/runner/v1", func(api chi.Router) {
		api.Use(runnerAuthentication(stubRunners{}, discardLogger()))
		newRunnerJobHandler(&RunnerWork{Jobs: jobs, Wishes: testWishes, Release: testRelease}, discardLogger(), shutdown, hold).register(api)
	})
	server := httptest.NewUnstartedServer(router)
	server.Config.ReadTimeout, server.Config.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func runnerCall(t *testing.T, server *httptest.Server, method, path string, body io.Reader) (int, string) {
	t.Helper()
	request, err := http.NewRequest(method, server.URL+"/runner/v1/"+path, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+goodRunnerToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(answer)
}

func TestRunnerBuildRoutes(t *testing.T) {
	builds := &stubJobs{}
	server := runnerServer(t, builds, context.Background(), time.Second)
	for _, tc := range []struct {
		method, path, body string
		status             int
		reported           string
	}{
		{"POST", "jobs/b1/heartbeat", "", 204, "alive r1 b1"},
		{"GET", "jobs/b1/input", "", 200, "input r1 b1"},
		{"POST", "jobs/b1/inspected", `{"runtime":"node"}`, 204, "inspected r1 b1 node"},
		{"POST", "jobs/b1/failure", `{"code":"node_build_failed"}`, 204, "failed r1 b1 node_build_failed"},
		{"PUT", "jobs/b1/release", "the release", 204, "release r1 b1 the release"},
		{"POST", "jobs/b1/stage", `{"stage":"release"}`, 204, "stage r1 b1 release"},
		{"POST", "jobs/b1/live", "", 204, "live r1 b1"},
		{"POST", "jobs/b1/inspected", `nonsense`, 409, ""},
		{"POST", "jobs/b1/stage", `{"code":"release"}`, 409, ""},
	} {
		builds.reported = ""
		status, body := runnerCall(t, server, tc.method, tc.path, strings.NewReader(tc.body))
		if status != tc.status || builds.reported != tc.reported {
			t.Errorf("%s: %d %s, reported %q", tc.path, status, body, builds.reported)
		}
		if tc.path == "jobs/b1/input" && body != "the source" {
			t.Errorf("source body %q", body)
		}
	}
	for want, err := range map[string]error{"job_gone": jobqueue.ErrGone, "job_report_invalid": jobqueue.ErrInvalid, "runner_work_unavailable": errors.New("secret detail")} {
		builds.err = err
		for _, call := range [][2]string{{"POST", "jobs/b1/heartbeat"}, {"GET", "jobs/b1/input"}, {"PUT", "jobs/b1/release"}} {
			if _, body := runnerCall(t, server, call[0], call[1], nil); !strings.Contains(body, want) || strings.Contains(body, "secret") || strings.Contains(body, "the source") {
				t.Errorf("%s with %v: %s", call[1], err, body)
			}
		}
	}
}

func TestReleaseLargerThanTheLimitIsRefused(t *testing.T) {
	builds := &stubJobs{}
	server := runnerServer(t, builds, context.Background(), time.Second)
	status, body := runnerCall(t, server, "PUT", "jobs/b1/release", bytes.NewReader(make([]byte, source.MaxArtifactBytes+1)))
	if status != http.StatusRequestEntityTooLarge || !strings.Contains(body, "release_too_large") || strings.HasPrefix(builds.reported, "release") {
		t.Fatalf("%d %s", status, body)
	}
}

// slowBody delivers its text only after the server's ordinary limits.
type slowBody struct{ io.Reader }

func (b *slowBody) Read(p []byte) (int, error) {
	time.Sleep(300 * time.Millisecond)
	return b.Reader.Read(p)
}

func TestASlowUploadIsNotCutOff(t *testing.T) {
	builds := &stubJobs{}
	server := runnerServer(t, builds, context.Background(), time.Second)
	if status, body := runnerCall(t, server, "PUT", "jobs/b1/release", &slowBody{strings.NewReader("slow release")}); status != 204 || builds.reported != "release r1 b1 slow release" {
		t.Fatalf("%d %s, reported %q", status, body, builds.reported)
	}
}

func TestClaimIsHeldPastTheServersOrdinaryTimeouts(t *testing.T) {
	builds := &stubJobs{claim: func(ctx context.Context) (jobqueue.Job, error) {
		select {
		case <-ctx.Done():
			return jobqueue.Job{}, jobqueue.ErrNone
		case <-time.After(300 * time.Millisecond): // three times the server's limits
			return jobqueue.Job{ID: "b1"}, nil
		}
	}}
	server := runnerServer(t, builds, context.Background(), 5*time.Second)
	if status, body := runnerCall(t, server, "POST", "jobs/claim", nil); status != 200 || strings.TrimSpace(body) != `{"id":"b1","kind":""}` {
		t.Fatalf("%d %s", status, body)
	}
}

func TestClaimWithoutWorkEndsAtTheHoldOrAtShutdown(t *testing.T) {
	builds := &stubJobs{claim: func(ctx context.Context) (jobqueue.Job, error) {
		<-ctx.Done()
		return jobqueue.Job{}, jobqueue.ErrNone
	}}
	server := runnerServer(t, builds, context.Background(), 200*time.Millisecond)
	if status, body := runnerCall(t, server, "POST", "jobs/claim", nil); status != 204 || body != "" {
		t.Fatalf("no work: %d %q", status, body)
	}
	shutdown, stop := context.WithCancel(context.Background())
	server = runnerServer(t, builds, shutdown, time.Minute)
	time.AfterFunc(50*time.Millisecond, stop)
	if status, _ := runnerCall(t, server, "POST", "jobs/claim", nil); status != 204 {
		t.Fatalf("shutdown: %d", status)
	}
}

func TestClaimSaysWhyThereIsNeverWork(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/runner/v1/jobs/claim", nil)
	request.Header.Set("Authorization", "Bearer "+goodRunnerToken)
	response := httptest.NewRecorder()
	bothDoors(stubRunners{}).ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "runner_jobs_off") {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
}

func TestRunnerReadsTheWishListAndLiveReleases(t *testing.T) {
	server := runnerServer(t, &stubJobs{}, context.Background(), 200*time.Millisecond)
	for _, tc := range []struct {
		path   string
		status int
		want   string
	}{
		{"apps", 200, `"version":"v1"`},
		{"apps?have=old", 200, `"application":"shop"`},
		{"apps?have=v1", 204, ""}, // held past the server's ordinary limits
		{"apps?have=broken", 503, "runner_work_unavailable"},
		{"releases/live", 200, "a live release"},
		{"releases/replaced", 404, "release_not_found"},
	} {
		if status, body := runnerCall(t, server, "GET", tc.path, nil); status != tc.status || !strings.Contains(body, tc.want) || strings.Contains(body, "secret") {
			t.Errorf("%s: %d %s", tc.path, status, body)
		}
	}
}
