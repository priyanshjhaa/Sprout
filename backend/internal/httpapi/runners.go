package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/priyanshjhaa/Sprout/backend/internal/runner"
)

// RunnerAuthenticator verifies a runner's token and names the runner.
type RunnerAuthenticator interface {
	Authenticate(ctx context.Context, token string) (runner.Identity, error)
}

type runnerContextKey struct{}

func runnerFromContext(ctx context.Context) runner.Identity {
	identity, _ := ctx.Value(runnerContextKey{}).(runner.Identity)
	return identity
}

// RegisterRunnerRoutes mounts the runner API at /runner/v1, outside /api/v1
// and its middleware. The two trees share no routes and no credentials: a
// session or a personal access token means nothing here, and a runner's token
// means nothing there. A route is open to runners only by being in this
// function. Creating runners is not here at all: that is sprout-admin's job.
// work is nil when Sprout builds and runs apps on its own machine; shutdown ends
// requests that are only waiting for work.
func RegisterRunnerRoutes(router chi.Router, runners RunnerAuthenticator, work *RunnerWork, logger *slog.Logger, shutdown context.Context) {
	router.Route("/runner/v1", func(api chi.Router) {
		api.Use(runnerAuthentication(runners, logger))
		api.Get("/self", func(w http.ResponseWriter, r *http.Request) {
			self := runnerFromContext(r.Context())
			writeJSON(w, http.StatusOK, runnerResponse{ID: self.ID, Name: self.Name})
		})
		handler := newRunnerJobHandler(work, logger, shutdown, claimHold)
		if work == nil {
			api.Post("/jobs/claim", handler.off)
			api.Get("/apps", handler.off)
			return
		}
		handler.register(api)
	})
}

type runnerResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func runnerAuthentication(runners RunnerAuthenticator, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestID := requestIDFromContext(r.Context())
			token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			identity, err := runners.Authenticate(r.Context(), token)
			if errors.Is(err, runner.ErrUnauthenticated) {
				writeAPIError(w, http.StatusUnauthorized, "runner_unauthenticated", "The runner token is invalid or revoked.", requestID)
				return
			}
			if err != nil {
				logger.ErrorContext(r.Context(), "runner lookup failed", "request_id", requestID)
				writeAPIError(w, http.StatusServiceUnavailable, "runner_lookup_unavailable", "The runner could not be verified. Try again.", requestID)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), runnerContextKey{}, identity)))
		})
	}
}
