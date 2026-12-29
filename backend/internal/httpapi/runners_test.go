package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/priyanshjhaa/Sprout/backend/internal/identity"
	"github.com/priyanshjhaa/Sprout/backend/internal/runner"
)

type stubRunners struct{ err error }

const (
	goodRunnerToken = "sprout_run_good"
	goodUserToken   = "sprout_pat_good"
)

func (s stubRunners) Authenticate(_ context.Context, token string) (runner.Identity, error) {
	if s.err != nil {
		return runner.Identity{}, s.err
	}
	if token != goodRunnerToken {
		return runner.Identity{}, runner.ErrUnauthenticated
	}
	return runner.Identity{ID: "r1", Name: "vps-1"}, nil
}

type stubUserTokens struct{}

func (stubUserTokens) Authenticate(_ context.Context, token string) (string, error) {
	if token != goodUserToken {
		return "", errors.New("the user API looked up a credential that is not a user's")
	}
	return "user-1", nil
}

// Both APIs on one router, wired as cmd/api does it.
func bothDoors(runners RunnerAuthenticator) http.Handler {
	router := NewRouter(discardLogger(), AlwaysReady)
	resolver := &stubPrincipalResolver{resolve: func(context.Context, string) (identity.Principal, error) {
		return identity.Principal{}, errors.New("no session is valid in this test")
	}}
	router.Route("/api/v1", func(api chi.Router) {
		api.Use(AuthenticationMiddleware(resolver, stubUserTokens{}, discardLogger()))
		api.Get("/me", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	})
	RegisterRunnerRoutes(router, runners, nil, discardLogger(), context.Background())
	return router
}

func call(handler http.Handler, path, authorization string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestEachCredentialOpensOnlyItsOwnDoor(t *testing.T) {
	handler := bothDoors(stubRunners{})
	for _, tc := range []struct {
		name, path, authorization string
		want                      int
	}{
		{"runner on the runner API", "/runner/v1/self", "Bearer " + goodRunnerToken, 200},
		{"user on the user API", "/api/v1/me", "Bearer " + goodUserToken, 200},
		{"runner on the user API", "/api/v1/me", "Bearer " + goodRunnerToken, 401},
		{"user on the runner API", "/runner/v1/self", "Bearer " + goodUserToken, 401},
		{"nobody on the runner API", "/runner/v1/self", "", 401},
		{"wrong scheme", "/runner/v1/self", "Basic " + goodRunnerToken, 401},
		{"unknown runner route", "/runner/v1/runners", "Bearer " + goodRunnerToken, 404},
	} {
		if response := call(handler, tc.path, tc.authorization); response.Code != tc.want {
			t.Errorf("%s: %d, want %d (%s)", tc.name, response.Code, tc.want, response.Body)
		}
	}
}

func TestRunnerSelfNamesTheRunner(t *testing.T) {
	response := call(bothDoors(stubRunners{}), "/runner/v1/self", "Bearer "+goodRunnerToken)
	var body map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || len(body) != 2 || body["id"] != "r1" || body["name"] != "vps-1" {
		t.Fatalf("body = %s (%v)", response.Body, err)
	}
}

// A runner stops on a refused token but retries through an outage, so the two
// must never look alike.
func TestRunnerLookupOutageIsNotARefusal(t *testing.T) {
	response := call(bothDoors(stubRunners{err: errors.New("database down")}), "/runner/v1/self", "Bearer "+goodRunnerToken)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "runner_lookup_unavailable") || strings.Contains(response.Body.String(), "database down") {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
}
