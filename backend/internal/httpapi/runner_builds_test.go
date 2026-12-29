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
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	"github.com/priyanshjhaa/Sprout/backend/internal/buildqueue"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
)

type stubBuilds struct {
	claim    func(context.Context) (build.Job, error)
	err      error
	reported string
}

func (s *stubBuilds) Claim(ctx context.Context, _ string) (build.Job, error) { return s.claim(ctx) }
func (s *stubBuilds) record(parts ...string) error {
	s.reported = strings.Join(parts, " ")
	return s.err
}
func (s *stubBuilds) Heartbeat(_ context.Context, runner, id string) error {
	return s.record("alive", runner, id)
}
func (s *stubBuilds) Source(_ context.Context, runner, id string) ([]byte, error) {
	return []byte("the source"), s.record("source", runner, id)
}
func (s *stubBuilds) Inspected(_ context.Context, runner, id, runtime string) error {
	return s.record("inspected", runner, id, runtime)
}
func (s *stubBuilds) Release(_ context.Context, runner, id string, archive []byte) error {
	return s.record("release", runner, id, string(archive))
}
func (s *stubBuilds) Fail(_ context.Context, runner, id, code string) error {
	return s.record("failed", runner, id, code)
}

// A real server with ordinary requests limited to a moment, so anything that
// needs longer has to have asked for it.
func runnerServer(t *testing.T, builds RunnerBuilds, shutdown context.Context, hold time.Duration) *httptest.Server {
	t.Helper()
	router := NewRouter(discardLogger(), AlwaysReady)
	router.Route("/runner/v1", func(api chi.Router) {
		api.Use(runnerAuthentication(stubRunners{}, discardLogger()))
		(&runnerBuildHandler{builds: builds, logger: discardLogger(), shutdown: shutdown, hold: hold, uploads: make(chan struct{}, 1)}).register(api)
	})
	server := httptest.NewUnstartedServer(router)
	server.Config.ReadTimeout, server.Config.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func runnerCall(t *testing.T, server *httptest.Server, method, path string, body io.Reader) (int, string) {
	t.Helper()
	request, err := http.NewRequest(method, server.URL+"/runner/v1/builds"+path, body)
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
	builds := &stubBuilds{}
	server := runnerServer(t, builds, context.Background(), time.Second)
	for _, tc := range []struct {
		method, path, body string
		status             int
		reported           string
	}{
		{"POST", "/b1/heartbeat", "", 204, "alive r1 b1"},
		{"GET", "/b1/source", "", 200, "source r1 b1"},
		{"POST", "/b1/inspected", `{"runtime":"node"}`, 204, "inspected r1 b1 node"},
		{"POST", "/b1/failure", `{"code":"node_build_failed"}`, 204, "failed r1 b1 node_build_failed"},
		{"PUT", "/b1/release", "the release", 204, "release r1 b1 the release"},
		{"POST", "/b1/inspected", `nonsense`, 409, ""},
	} {
		builds.reported = ""
		status, body := runnerCall(t, server, tc.method, tc.path, strings.NewReader(tc.body))
		if status != tc.status || builds.reported != tc.reported {
			t.Errorf("%s: %d %s, reported %q", tc.path, status, body, builds.reported)
		}
		if tc.path == "/b1/source" && body != "the source" {
			t.Errorf("source body %q", body)
		}
	}
	for want, err := range map[string]error{"build_gone": buildqueue.ErrGone, "build_report_invalid": buildqueue.ErrInvalid, "runner_builds_unavailable": errors.New("secret detail")} {
		builds.err = err
		for _, call := range [][2]string{{"POST", "/b1/heartbeat"}, {"GET", "/b1/source"}, {"PUT", "/b1/release"}} {
			if _, body := runnerCall(t, server, call[0], call[1], nil); !strings.Contains(body, want) || strings.Contains(body, "secret") || strings.Contains(body, "the source") {
				t.Errorf("%s with %v: %s", call[1], err, body)
			}
		}
	}
}

func TestReleaseLargerThanTheLimitIsRefused(t *testing.T) {
	builds := &stubBuilds{}
	server := runnerServer(t, builds, context.Background(), time.Second)
	status, body := runnerCall(t, server, "PUT", "/b1/release", bytes.NewReader(make([]byte, source.MaxArtifactBytes+1)))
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
	builds := &stubBuilds{}
	server := runnerServer(t, builds, context.Background(), time.Second)
	if status, body := runnerCall(t, server, "PUT", "/b1/release", &slowBody{strings.NewReader("slow release")}); status != 204 || builds.reported != "release r1 b1 slow release" {
		t.Fatalf("%d %s, reported %q", status, body, builds.reported)
	}
}

func TestClaimIsHeldPastTheServersOrdinaryTimeouts(t *testing.T) {
	builds := &stubBuilds{claim: func(ctx context.Context) (build.Job, error) {
		select {
		case <-ctx.Done():
			return build.Job{}, buildqueue.ErrNone
		case <-time.After(300 * time.Millisecond): // three times the server's limits
			return build.Job{ID: "b1"}, nil
		}
	}}
	server := runnerServer(t, builds, context.Background(), 5*time.Second)
	if status, body := runnerCall(t, server, "POST", "/claim", nil); status != 200 || strings.TrimSpace(body) != `{"id":"b1"}` {
		t.Fatalf("%d %s", status, body)
	}
}

func TestClaimWithoutWorkEndsAtTheHoldOrAtShutdown(t *testing.T) {
	builds := &stubBuilds{claim: func(ctx context.Context) (build.Job, error) {
		<-ctx.Done()
		return build.Job{}, buildqueue.ErrNone
	}}
	server := runnerServer(t, builds, context.Background(), 200*time.Millisecond)
	if status, body := runnerCall(t, server, "POST", "/claim", nil); status != 204 || body != "" {
		t.Fatalf("no work: %d %q", status, body)
	}
	shutdown, stop := context.WithCancel(context.Background())
	server = runnerServer(t, builds, shutdown, time.Minute)
	time.AfterFunc(50*time.Millisecond, stop)
	if status, _ := runnerCall(t, server, "POST", "/claim", nil); status != 204 {
		t.Fatalf("shutdown: %d", status)
	}
}

func TestClaimSaysWhyThereIsNeverWork(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/runner/v1/builds/claim", nil)
	request.Header.Set("Authorization", "Bearer "+goodRunnerToken)
	response := httptest.NewRecorder()
	bothDoors(stubRunners{}).ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "runner_builds_off") {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
}
