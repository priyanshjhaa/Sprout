package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	"github.com/priyanshjhaa/Sprout/backend/internal/buildqueue"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
)

const (
	// claimHold is how long an idle runner's request for work is kept open. It
	// stays under the half minute or so after which proxies cut idle requests.
	claimHold = 25 * time.Second
	// transferTimeout bounds one source download or release upload.
	transferTimeout = 2 * time.Minute
	// maxReleaseUploads bounds memory: each upload is held whole until stored.
	maxReleaseUploads = 2
)

// RunnerBuilds is what a runner may do with builds. Every call names the
// runner, and a build is only ever visible to the runner that holds it.
// *buildqueue.Queue implements it.
type RunnerBuilds interface {
	Claim(ctx context.Context, runner string) (build.Job, error)
	Heartbeat(ctx context.Context, runner, id string) error
	Source(ctx context.Context, runner, id string) ([]byte, error)
	Inspected(ctx context.Context, runner, id, runtime string) error
	Release(ctx context.Context, runner, id string, archive []byte) error
	Fail(ctx context.Context, runner, id, code string) error
}

type runnerBuildHandler struct {
	builds   RunnerBuilds
	logger   *slog.Logger
	shutdown context.Context
	hold     time.Duration
	uploads  chan struct{}
}

func (h *runnerBuildHandler) register(api chi.Router) {
	api.Post("/builds/claim", h.claim)
	api.Post("/builds/{buildId}/heartbeat", h.report(func(r *http.Request, runner, id string) error {
		return h.builds.Heartbeat(r.Context(), runner, id)
	}))
	api.Get("/builds/{buildId}/source", h.source)
	api.Post("/builds/{buildId}/inspected", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Runtime string `json:"runtime"`
		}
		if decodeJSON(w, r, &body) != nil {
			h.respond(w, r, buildqueue.ErrInvalid)
			return
		}
		h.report(func(r *http.Request, runner, id string) error {
			return h.builds.Inspected(r.Context(), runner, id, body.Runtime)
		})(w, r)
	})
	api.Post("/builds/{buildId}/failure", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Code string `json:"code"`
		}
		if decodeJSON(w, r, &body) != nil {
			h.respond(w, r, buildqueue.ErrInvalid)
			return
		}
		h.report(func(r *http.Request, runner, id string) error {
			return h.builds.Fail(r.Context(), runner, id, body.Code)
		})(w, r)
	})
	api.Put("/builds/{buildId}/release", h.release)
}

// claim answers as soon as a build is waiting, or says there is none after
// claimHold, and the runner asks again (long polling).
func (h *runnerBuildHandler) claim(w http.ResponseWriter, r *http.Request) {
	if h.builds == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "runner_builds_off", "This Sprout builds on its own machine. Set SPROUT_BUILDER=runner to hand builds to runners.", requestIDFromContext(r.Context()))
		return
	}
	if !h.extend(w, r, h.hold+10*time.Second) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.hold)
	defer cancel()
	// An API that is shutting down must not wait for idle runners.
	defer context.AfterFunc(h.shutdown, cancel)()
	job, err := h.builds.Claim(ctx, runnerFromContext(r.Context()).ID)
	if errors.Is(err, buildqueue.ErrNone) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		h.respond(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID string `json:"id"`
	}{job.ID})
}

func (h *runnerBuildHandler) source(w http.ResponseWriter, r *http.Request) {
	if !h.extend(w, r, transferTimeout) {
		return
	}
	archive, err := h.builds.Source(r.Context(), runnerFromContext(r.Context()).ID, chi.URLParam(r, "buildId"))
	if err != nil {
		h.respond(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(archive)
}

func (h *runnerBuildHandler) release(w http.ResponseWriter, r *http.Request) {
	runner, id := runnerFromContext(r.Context()).ID, chi.URLParam(r, "buildId")
	// Ask before reading: an upload nobody wants should cost nothing.
	if err := h.builds.Heartbeat(r.Context(), runner, id); err != nil {
		h.respond(w, r, err)
		return
	}
	select {
	case h.uploads <- struct{}{}:
		defer func() { <-h.uploads }()
	default:
		writeAPIError(w, http.StatusServiceUnavailable, "runner_uploads_busy", "Too many releases are being uploaded. Try again.", requestIDFromContext(r.Context()))
		return
	}
	if !h.extend(w, r, transferTimeout) {
		return
	}
	archive, err := io.ReadAll(http.MaxBytesReader(w, r.Body, source.MaxArtifactBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "release_too_large", "The release is larger than 64 MiB.", requestIDFromContext(r.Context()))
		return
	}
	if err != nil {
		h.respond(w, r, err)
		return
	}
	h.respond(w, r, h.builds.Release(r.Context(), runner, id, archive))
}

func (h *runnerBuildHandler) report(send func(r *http.Request, runner, id string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.respond(w, r, send(r, runnerFromContext(r.Context()).ID, chi.URLParam(r, "buildId")))
	}
}

// extend gives one request more time than the server allows ordinary ones,
// both to arrive in full and to be answered.
func (h *runnerBuildHandler) extend(w http.ResponseWriter, r *http.Request, by time.Duration) bool {
	controller, deadline := http.NewResponseController(w), time.Now().Add(by)
	if err := errors.Join(controller.SetReadDeadline(deadline), controller.SetWriteDeadline(deadline)); err != nil {
		h.respond(w, r, err)
		return false
	}
	return true
}

func (h *runnerBuildHandler) respond(w http.ResponseWriter, r *http.Request, err error) {
	requestID := requestIDFromContext(r.Context())
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, buildqueue.ErrGone):
		writeAPIError(w, http.StatusGone, "build_gone", "This runner does not hold that build. It finished, was cancelled or its lease ran out; stop working on it.", requestID)
	case errors.Is(err, buildqueue.ErrInvalid):
		writeAPIError(w, http.StatusConflict, "build_report_invalid", "The report does not fit this build.", requestID)
	default:
		if r.Context().Err() == nil {
			h.logger.ErrorContext(r.Context(), "runner build request failed", "request_id", requestID)
		}
		writeAPIError(w, http.StatusServiceUnavailable, "runner_builds_unavailable", "The build could not be updated. Try again.", requestID)
	}
}
