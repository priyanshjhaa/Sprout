// Package jobqueue hands work to runners on other machines. There are two kinds
// of job: build turns source into a release, and launch starts a release for the
// first time and proves it healthy. To the deployment worker a Queue looks like
// doing the work here: Build and Launch block until it is done. Behind them, a
// runner has asked for work, been given the job on a lease, and reported back.
//
// Leases live in memory. The API is one process by design (it holds a database
// lock to prove it) and already fails unfinished deployments when it restarts,
// so a lease that outlived the process would have nothing left to protect.
package jobqueue

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/build"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
)

const (
	// Lease is how long a runner keeps a job without being heard from.
	Lease = time.Minute
	// Patience is how long a job waits while no runner is heard from at all.
	// A runner that is only busy keeps every waiting job alive.
	Patience = time.Minute
)

var (
	// ErrNone means no job turned up before the caller's deadline.
	ErrNone = errors.New("no job is waiting")
	// ErrGone means the runner does not hold this job: it finished, was
	// cancelled, the lease ran out, or it was never this runner's. The runner
	// is told the same in every case, and should stop.
	ErrGone = errors.New("the runner does not hold this job")
	// ErrInvalid means the report makes no sense for this job right now.
	ErrInvalid = errors.New("the report does not fit this job")

	// errUnheard means the runner given a job never spoke about it, most
	// likely because it never received the answer. Nothing has started, so
	// the job is safe to offer again.
	errUnheard = errors.New("the runner never started this job")
)

// Recorder stores which runner was given a deployment's build.
type Recorder interface {
	AssignRunner(ctx context.Context, deploymentID, runnerID string) error
}

// The kinds of job.
const (
	KindBuild  = "build"
	KindLaunch = "launch"
)

// Job is what a runner is told about its work. ID names the job, not the
// deployment: a deployment has a build and then a launch, and a late message
// about the first must not be taken for the second.
type Job struct {
	ID     string  `json:"id"`
	Kind   string  `json:"kind"`
	Launch *Launch `json:"launch,omitempty"`

	input []byte // the source to build, or the release to launch
}

// Launch names the release to start. SHA256 lets the runner use its own copy.
type Launch struct {
	ApplicationID string `json:"applicationId"`
	DeploymentID  string `json:"deploymentId"`
	Runtime       string `json:"runtime"`
	SHA256        string `json:"sha256"`
}

type Queue struct {
	recorder        Recorder
	lease, patience time.Duration
	offers          chan *lease // unbuffered: a job meets a waiting runner

	mu     sync.Mutex
	leases map[string]*lease // by job ID
	seen   time.Time         // when any runner was last heard from
}

// lease is one runner's hold on one job. The goroutine in Build or Launch owns
// the job's progress; runners' requests only send reports to it.
type lease struct {
	job     Job
	runner  string        // set by Claim before taken is answered
	taken   chan bool     // false: the runner left, offer the job again
	reports chan report   // received only by follow
	done    chan struct{} // closed once the lease has ended
}

type report struct {
	kind  reportKind
	text  string // the runtime, stage or failure code
	bytes []byte
	reply chan error // buffered, answered exactly once
}

type reportKind int

const (
	alive reportKind = iota
	failed
	inspected // build: the source passed its checks
	released  // build: here is the release
	entered   // launch: a new stage began
	live      // launch: the app is healthy
)

// handler reacts to one report that only its kind of job understands. reply
// goes to the runner; when ended is true the job is over, with err.
type handler func(r report) (reply error, ended bool, err error)

func New(recorder Recorder) *Queue { return newQueue(recorder, Lease, Patience) }

func newQueue(recorder Recorder, hold, patience time.Duration) *Queue {
	return &Queue{recorder: recorder, lease: hold, patience: patience, offers: make(chan *lease), leases: map[string]*lease{}}
}

// Build waits for a runner to take job and finish it. Cancelling ctx ends the
// lease, which the runner learns from its next report.
func (q *Queue) Build(ctx context.Context, job build.Job, onInspected func(runtime string) error) (build.Output, error) {
	var output build.Output
	given := func(runner string) error { return q.recorder.AssignRunner(ctx, job.ID, runner) }
	err := q.do(ctx, Job{ID: "build-" + job.ID, Kind: KindBuild, input: job.Source}, given, func(r report) (error, bool, error) {
		switch {
		case r.kind == inspected && output.Runtime != "" && r.text == output.Runtime:
			return nil, false, nil // heard twice: a retry, not a mistake
		case r.kind == inspected && output.Runtime == "" && known(r.text):
			if err := onInspected(r.text); err != nil {
				return ErrGone, true, err
			}
			output.Runtime = r.text
			return nil, false, nil
		case r.kind == released && output.Runtime != "" && len(r.bytes) > 0:
			output.Archive = r.bytes
			return nil, true, nil
		}
		return ErrInvalid, false, nil
	})
	if err != nil {
		return build.Output{}, err
	}
	return output, nil
}

// launchStages are the stages of a launch, in order.
var launchStages = []string{"provision", "release", "health_check"}

// Launch has a runner start release and waits until it is healthy, calling
// stage as each stage after the first begins.
func (q *Queue) Launch(ctx context.Context, release rt.Release, stored artifact.Descriptor, archive []byte, stage func(string) error) error {
	at := 0
	job := Job{ID: "launch-" + release.DeploymentID, Kind: KindLaunch, input: archive,
		Launch: &Launch{ApplicationID: release.ApplicationID, DeploymentID: release.DeploymentID, Runtime: release.Runtime, SHA256: stored.SHA256}}
	return q.do(ctx, job, nil, func(r report) (error, bool, error) {
		switch {
		case r.kind == entered && r.text == launchStages[at]:
			return nil, false, nil // heard twice
		case r.kind == entered && at+1 < len(launchStages) && r.text == launchStages[at+1]:
			if err := stage(r.text); err != nil {
				return ErrGone, true, err
			}
			at++
			return nil, false, nil
		case r.kind == live && at == len(launchStages)-1:
			return nil, true, nil
		}
		return ErrInvalid, false, nil
	})
}

// Settle does nothing: runners compare what they hold with the wish list and
// remove what is not on it, whether or not they are reachable right now.
func (q *Queue) Settle(context.Context, rt.Release, bool) {}

// do offers job until a runner has started it, and sees it through.
func (q *Queue) do(ctx context.Context, job Job, given func(runner string) error, handle handler) error {
	for {
		held, err := q.offer(ctx, job)
		if err != nil {
			return err
		}
		if given != nil {
			err = given(held.runner)
		}
		if err != nil {
			err = &build.Failure{Code: "progress_unavailable", Err: err}
		} else {
			err = q.follow(ctx, held, handle)
		}
		q.end(held)
		if !errors.Is(err, errUnheard) {
			return err
		}
	}
}

// offer waits until a runner takes the job.
func (q *Queue) offer(ctx context.Context, job Job) (*lease, error) {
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

// follow handles the runner's reports, one at a time, until the job ends.
func (q *Queue) follow(ctx context.Context, held *lease, handle handler) error {
	expiry := time.NewTimer(q.lease)
	defer expiry.Stop()
	heard := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-expiry.C:
			if !heard {
				return errUnheard
			}
			// Work had started, and nobody can say how far it got.
			return &build.Failure{Code: "runner_lost"}
		case r := <-held.reports:
			heard = true
			expiry.Reset(q.lease)
			switch r.kind {
			case alive:
				r.reply <- nil
			case failed:
				r.reply <- nil
				return &build.Failure{Code: r.text}
			default:
				reply, ended, err := handle(r)
				r.reply <- reply
				if ended {
					return err
				}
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

// Claim gives runner the next job, waiting for one until ctx ends (ErrNone).
func (q *Queue) Claim(ctx context.Context, runner string) (Job, error) {
	q.heard()
	defer q.heard()
	select {
	case <-ctx.Done():
		return Job{}, ErrNone
	case held := <-q.offers:
		// Both can be ready at once, and select then picks either. Never give
		// a job to a runner that has already hung up.
		if ctx.Err() != nil {
			held.taken <- false
			return Job{}, ErrNone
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

// Input returns the archive the job works on, to the runner that holds it.
func (q *Queue) Input(ctx context.Context, runner, id string) ([]byte, error) {
	held, err := q.find(runner, id)
	if err != nil {
		return nil, err
	}
	return held.job.input, q.send(ctx, runner, id, report{kind: alive})
}

// Inspected reports that a build's source passed its checks and what kind of
// app it is.
func (q *Queue) Inspected(ctx context.Context, runner, id, runtime string) error {
	return q.send(ctx, runner, id, report{kind: inspected, text: runtime})
}

// Release delivers a finished build and ends its lease. A runner that missed
// the answer and sends it again gets ErrGone, which also means "stop".
func (q *Queue) Release(ctx context.Context, runner, id string, archive []byte) error {
	return q.send(ctx, runner, id, report{kind: released, bytes: archive})
}

// Stage reports that a launch entered its next stage.
func (q *Queue) Stage(ctx context.Context, runner, id, stage string) error {
	return q.send(ctx, runner, id, report{kind: entered, text: stage})
}

// Live reports that a launched app is healthy, and ends the lease.
func (q *Queue) Live(ctx context.Context, runner, id string) error {
	return q.send(ctx, runner, id, report{kind: live})
}

// Fail ends the job with a stable failure code.
func (q *Queue) Fail(ctx context.Context, runner, id, code string) error {
	return q.send(ctx, runner, id, report{kind: failed, text: code})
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
