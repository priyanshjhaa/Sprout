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
	"github.com/priyanshjhaa/Sprout/backend/internal/deployment"
	"github.com/priyanshjhaa/Sprout/backend/internal/jobqueue"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
	"github.com/priyanshjhaa/Sprout/backend/internal/wishlist"
)

const (
	// claimHold is how long an idle runner's request for work is kept open. It
	// stays under the half minute or so after which proxies cut idle requests.
	claimHold = 25 * time.Second
	// transferTimeout bounds one source download or release upload.
	transferTimeout = 2 * time.Minute
	// maxReleaseUploads bounds memory: each upload is held whole until stored.
	maxReleaseUploads = 2
	// maxReleaseDownloads does the same for releases on their way out.
	maxReleaseDownloads = 2
)

// RunnerJobs is what a runner may do with jobs. Every call names the runner,
// and a job is only ever visible to the runner that holds it.
// *jobqueue.Queue implements it.
type RunnerJobs interface {
	Claim(ctx context.Context, runner string) (jobqueue.Job, error)
	Heartbeat(ctx context.Context, runner, id string) error
	Input(ctx context.Context, runner, id string) ([]byte, error)
	Inspected(ctx context.Context, runner, id, runtime string) error
	Release(ctx context.Context, runner, id string, archive []byte) error
	Stage(ctx context.Context, runner, id, stage string) error
	Live(ctx context.Context, runner, id string) error
	Fail(ctx context.Context, runner, id, code string) error
}

// RunnerWork is everything head office offers runners.
type RunnerWork struct {
	Jobs RunnerJobs
	// Wishes returns the wish list once its version is not have, or
	// wishlist.ErrUnchanged when ctx ends first.
	Wishes func(ctx context.Context, have string) (wishlist.List, error)
	// Release loads a live release by its artifact ID, or fails with
	// deployment.ErrNotFound.
	Release func(ctx context.Context, artifactID string) ([]byte, error)
}

type runnerJobHandler struct {
	work      *RunnerWork
	logger    *slog.Logger
	shutdown  context.Context
	hold      time.Duration
	uploads   chan struct{}
	downloads chan struct{}
}

func newRunnerJobHandler(work *RunnerWork, logger *slog.Logger, shutdown context.Context, hold time.Duration) *runnerJobHandler {
	return &runnerJobHandler{work: work, logger: logger, shutdown: shutdown, hold: hold,
		uploads: make(chan struct{}, maxReleaseUploads), downloads: make(chan struct{}, maxReleaseDownloads)}
}

func (h *runnerJobHandler) register(api chi.Router) {
	api.Get("/apps", h.apps)
	api.Get("/releases/{artifactId}", h.download)
	api.Post("/jobs/claim", h.claim)
	api.Get("/jobs/{jobId}/input", h.input)
	api.Put("/jobs/{jobId}/release", h.release)
	api.Post("/jobs/{jobId}/heartbeat", h.report(func(ctx context.Context, runner, id string) error {
		return h.work.Jobs.Heartbeat(ctx, runner, id)
	}))
	api.Post("/jobs/{jobId}/live", h.report(func(ctx context.Context, runner, id string) error {
		return h.work.Jobs.Live(ctx, runner, id)
	}))
	api.Post("/jobs/{jobId}/inspected", h.reportText("runtime", func(ctx context.Context, runner, id, runtime string) error {
		return h.work.Jobs.Inspected(ctx, runner, id, runtime)
	}))
	api.Post("/jobs/{jobId}/stage", h.reportText("stage", func(ctx context.Context, runner, id, stage string) error {
		return h.work.Jobs.Stage(ctx, runner, id, stage)
	}))
	api.Post("/jobs/{jobId}/failure", h.reportText("code", func(ctx context.Context, runner, id, code string) error {
		return h.work.Jobs.Fail(ctx, runner, id, code)
	}))
}

// off explains why there is never any work, when Sprout runs everything itself.
func (h *runnerJobHandler) off(w http.ResponseWriter, r *http.Request) {
	writeAPIError(w, http.StatusServiceUnavailable, "runner_jobs_off", "This Sprout builds and runs apps on its own machine. Set SPROUT_RUN_ON=runner to use runners.", requestIDFromContext(r.Context()))
}

// waiting is the context of a held request: it ends after the hold, when the
// runner hangs up, or when the API shuts down, which must not wait for idle
// runners.
func (h *runnerJobHandler) waiting(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(r.Context(), h.hold)
	stop := context.AfterFunc(h.shutdown, cancel)
	return ctx, func() { stop(); cancel() }
}

// apps answers with the wish list as soon as it is not the version the runner
// already has, or says so after the hold.
func (h *runnerJobHandler) apps(w http.ResponseWriter, r *http.Request) {
	if !h.extend(w, r, h.hold+10*time.Second) {
		return
	}
	ctx, cancel := h.waiting(r)
	defer cancel()
	list, err := h.work.Wishes(ctx, r.URL.Query().Get("have"))
	if errors.Is(err, wishlist.ErrUnchanged) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		h.respond(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// download sends a live release. Waiting for a turn, rather than refusing, is
// kinder here: a visitor may be waiting for the app to wake.
func (h *runnerJobHandler) download(w http.ResponseWriter, r *http.Request) {
	if !h.extend(w, r, transferTimeout) {
		return
	}
	select {
	case h.downloads <- struct{}{}:
		defer func() { <-h.downloads }()
	case <-r.Context().Done():
		return
	}
	archive, err := h.work.Release(r.Context(), chi.URLParam(r, "artifactId"))
	if errors.Is(err, deployment.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "release_not_found", "There is no live release with that ID.", requestIDFromContext(r.Context()))
		return
	}
	if err != nil {
		h.respond(w, r, err)
		return
	}
	sendArchive(w, archive)
}

func sendArchive(w http.ResponseWriter, archive []byte) {
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(archive)
}

// claim answers as soon as a job is waiting, or says there is none after the
// hold, and the runner asks again (long polling).
func (h *runnerJobHandler) claim(w http.ResponseWriter, r *http.Request) {
	if !h.extend(w, r, h.hold+10*time.Second) {
		return
	}
	ctx, cancel := h.waiting(r)
	defer cancel()
	job, err := h.work.Jobs.Claim(ctx, runnerFromContext(r.Context()).ID)
	if errors.Is(err, jobqueue.ErrNone) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		h.respond(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (h *runnerJobHandler) input(w http.ResponseWriter, r *http.Request) {
	if !h.extend(w, r, transferTimeout) {
		return
	}
	archive, err := h.work.Jobs.Input(r.Context(), runnerFromContext(r.Context()).ID, chi.URLParam(r, "jobId"))
	if err != nil {
		h.respond(w, r, err)
		return
	}
	sendArchive(w, archive)
}

func (h *runnerJobHandler) release(w http.ResponseWriter, r *http.Request) {
	runner, id := runnerFromContext(r.Context()).ID, chi.URLParam(r, "jobId")
	// Ask before reading: an upload nobody wants should cost nothing.
	if err := h.work.Jobs.Heartbeat(r.Context(), runner, id); err != nil {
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
	h.respond(w, r, h.work.Jobs.Release(r.Context(), runner, id, archive))
}

func (h *runnerJobHandler) report(send func(ctx context.Context, runner, id string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.respond(w, r, send(r.Context(), runnerFromContext(r.Context()).ID, chi.URLParam(r, "jobId")))
	}
}

// reportText is report for a message with one named string, such as
// {"stage": "release"}.
func (h *runnerJobHandler) reportText(name string, send func(ctx context.Context, runner, id, text string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if decodeJSON(w, r, &body) != nil || len(body) != 1 || body[name] == "" {
			h.respond(w, r, jobqueue.ErrInvalid)
			return
		}
		h.report(func(ctx context.Context, runner, id string) error { return send(ctx, runner, id, body[name]) })(w, r)
	}
}

// extend gives one request more time than the server allows ordinary ones,
// both to arrive in full and to be answered.
func (h *runnerJobHandler) extend(w http.ResponseWriter, r *http.Request, by time.Duration) bool {
	controller, deadline := http.NewResponseController(w), time.Now().Add(by)
	if err := errors.Join(controller.SetReadDeadline(deadline), controller.SetWriteDeadline(deadline)); err != nil {
		h.respond(w, r, err)
		return false
	}
	return true
}

func (h *runnerJobHandler) respond(w http.ResponseWriter, r *http.Request, err error) {
	requestID := requestIDFromContext(r.Context())
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, jobqueue.ErrGone):
		writeAPIError(w, http.StatusGone, "job_gone", "This runner does not hold that job. It finished, was cancelled or its lease ran out; stop working on it.", requestID)
	case errors.Is(err, jobqueue.ErrInvalid):
		writeAPIError(w, http.StatusConflict, "job_report_invalid", "The report does not fit this job.", requestID)
	default:
		if r.Context().Err() == nil {
			h.logger.ErrorContext(r.Context(), "runner request failed", "request_id", requestID)
		}
		writeAPIError(w, http.StatusServiceUnavailable, "runner_work_unavailable", "Sprout could not do that right now. Try again.", requestID)
	}
}
