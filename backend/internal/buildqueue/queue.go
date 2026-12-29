// Package buildqueue hands builds to runners on other machines. To the
// deployment worker a Queue looks like any other builder: Build blocks until
// the release is ready. Behind it, a runner has asked for work, been given the
// job on a lease, and reported back.
//
// Leases live in memory. The API is one process by design (it holds a database
// lock to prove it) and already fails unfinished deployments when it restarts,
// so a lease that outlived the process would have nothing left to protect.
package buildqueue

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
)

const (
	// Lease is how long a runner keeps a build without being heard from.
	Lease = time.Minute
	// Patience is how long a build waits while no runner is heard from at all.
	// A runner that is only busy keeps every waiting build alive.
	Patience = time.Minute
)

var (
	// ErrNone means no build turned up before the caller's deadline.
	ErrNone = errors.New("no build is waiting")
	// ErrGone means the runner does not hold this build: it finished, was
	// cancelled, the lease ran out, or it was never this runner's. The runner
	// is told the same in every case, and should stop.
	ErrGone = errors.New("the runner does not hold this build")
	// ErrInvalid means the report makes no sense for this build right now.
	ErrInvalid = errors.New("the report does not fit this build")

	// errUnheard means the runner given a build never spoke about it, most
	// likely because it never received the answer. Nothing has started, so
	// the build is safe to offer again.
	errUnheard = errors.New("the runner never started this build")
)

// Recorder stores which runner was given a deployment's build.
type Recorder interface {
	AssignRunner(ctx context.Context, deploymentID, runnerID string) error
}

type Queue struct {
	recorder        Recorder
	lease, patience time.Duration
	offers          chan *lease // unbuffered: a build meets a waiting runner

	mu     sync.Mutex
	leases map[string]*lease // by build ID
	seen   time.Time         // when any runner was last heard from
}

// lease is one runner's hold on one build. The goroutine in Build owns its
// progress; runners' requests only send reports to it.
type lease struct {
	job     build.Job
	runner  string        // set by Claim before taken is answered
	taken   chan bool     // false: the runner left, offer the build again
	reports chan report   // received only by follow
	done    chan struct{} // closed once the lease has ended
}

type report struct {
	kind    reportKind
	runtime string
	archive []byte
	code    string
	reply   chan error // buffered, answered exactly once
}

type reportKind int

const (
	alive reportKind = iota
	inspectedSource
	released
	failed
)

func New(recorder Recorder) *Queue { return newQueue(recorder, Lease, Patience) }

func newQueue(recorder Recorder, hold, patience time.Duration) *Queue {
	return &Queue{recorder: recorder, lease: hold, patience: patience, offers: make(chan *lease), leases: map[string]*lease{}}
}

// Build waits for a runner to take job and finish it. Cancelling ctx ends the
// lease, which the runner learns from its next report.
func (q *Queue) Build(ctx context.Context, job build.Job, inspected func(runtime string) error) (build.Output, error) {
	for {
		held, err := q.offer(ctx, job)
		if err != nil {
			return build.Output{}, err
		}
		output, err := q.follow(ctx, held, inspected)
		q.end(held)
		if !errors.Is(err, errUnheard) {
			return output, err
		}
	}
}

// offer waits until a runner takes the build.
func (q *Queue) offer(ctx context.Context, job build.Job) (*lease, error) {
	offered := time.Now()
	for {
		wait := q.patience - time.Since(q.lastSeen(offered))
		if wait <= 0 {
			return nil, &build.Failure{Code: "runner_unavailable"}
		}
		held := &lease{job: job, taken: make(chan bool, 1), reports: make(chan report), done: make(chan struct{})}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C: // look again: a runner may have been heard from since
		case q.offers <- held:
			timer.Stop()
			if <-held.taken {
				return held, nil
			}
		}
	}
}

// follow handles the runner's reports, one at a time, until the build ends.
func (q *Queue) follow(ctx context.Context, held *lease, inspected func(runtime string) error) (build.Output, error) {
	if err := q.recorder.AssignRunner(ctx, held.job.ID, held.runner); err != nil {
		return build.Output{}, &build.Failure{Code: "progress_unavailable", Err: err}
	}
	expiry := time.NewTimer(q.lease)
	defer expiry.Stop()
	heard, runtime := false, ""
	for {
		select {
		case <-ctx.Done():
			return build.Output{}, ctx.Err()
		case <-expiry.C:
			if !heard {
				return build.Output{}, errUnheard
			}
			// Work had started, and nobody can say how far it got.
			return build.Output{}, &build.Failure{Code: "runner_lost"}
		case r := <-held.reports:
			heard = true
			expiry.Reset(q.lease)
			switch r.kind {
			case alive:
				r.reply <- nil
			case inspectedSource:
				if runtime != "" && r.runtime == runtime {
					r.reply <- nil // heard twice: a retry, not a mistake
					continue
				}
				if runtime != "" || !known(r.runtime) {
					r.reply <- ErrInvalid
					continue
				}
				if err := inspected(r.runtime); err != nil {
					r.reply <- ErrGone
					return build.Output{}, err
				}
				runtime = r.runtime
				r.reply <- nil
			case released:
				if runtime == "" || len(r.archive) == 0 {
					r.reply <- ErrInvalid
					continue
				}
				r.reply <- nil
				return build.Output{Runtime: runtime, Archive: r.archive}, nil
			case failed:
				r.reply <- nil
				return build.Output{}, &build.Failure{Code: r.code}
			}
		}
	}
}

func known(runtime string) bool {
	return runtime == rt.RuntimeNode || runtime == rt.RuntimePython || runtime == rt.RuntimeStatic
}

func (q *Queue) end(held *lease) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.leases, held.job.ID)
	close(held.done)
}

// Claim gives runner the next build, waiting for one until ctx ends (ErrNone).
func (q *Queue) Claim(ctx context.Context, runner string) (build.Job, error) {
	q.heard()
	defer q.heard()
	select {
	case <-ctx.Done():
		return build.Job{}, ErrNone
	case held := <-q.offers:
		// Both can be ready at once, and select then picks either. Never give
		// a build to a runner that has already hung up.
		if ctx.Err() != nil {
			held.taken <- false
			return build.Job{}, ErrNone
		}
		held.runner = runner
		q.mu.Lock()
		q.leases[held.job.ID] = held
		q.mu.Unlock()
		held.taken <- true
		return held.job, nil
	}
}

// Heartbeat extends the lease.
func (q *Queue) Heartbeat(ctx context.Context, runner, id string) error {
	return q.send(ctx, runner, id, report{kind: alive})
}

// Source returns the archive to build, to the runner that holds the build.
func (q *Queue) Source(ctx context.Context, runner, id string) ([]byte, error) {
	held, err := q.find(runner, id)
	if err != nil {
		return nil, err
	}
	return held.job.Source, q.send(ctx, runner, id, report{kind: alive})
}

// Inspected reports that the source passed its checks and what kind of app it
// is. Repeating it is harmless.
func (q *Queue) Inspected(ctx context.Context, runner, id, runtime string) error {
	return q.send(ctx, runner, id, report{kind: inspectedSource, runtime: runtime})
}

// Release delivers the finished build and ends the lease. A runner that missed
// the answer and sends it again gets ErrGone, which also means "stop".
func (q *Queue) Release(ctx context.Context, runner, id string, archive []byte) error {
	return q.send(ctx, runner, id, report{kind: released, archive: archive})
}

// Fail ends the build with a stable failure code.
func (q *Queue) Fail(ctx context.Context, runner, id, code string) error {
	return q.send(ctx, runner, id, report{kind: failed, code: code})
}

func (q *Queue) find(runner, id string) (*lease, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	held := q.leases[id]
	if held == nil || held.runner != runner {
		return nil, ErrGone
	}
	return held, nil
}

func (q *Queue) send(ctx context.Context, runner, id string, r report) error {
	q.heard()
	held, err := q.find(runner, id)
	if err != nil {
		return err
	}
	r.reply = make(chan error, 1)
	select {
	case held.reports <- r:
	case <-held.done:
		return ErrGone
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-r.reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (q *Queue) heard() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.seen = time.Now()
}

// lastSeen is when a runner was last heard from, or since if that is later.
func (q *Queue) lastSeen(since time.Time) time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.seen.After(since) {
		return q.seen
	}
	return since
}
