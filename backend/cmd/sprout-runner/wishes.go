package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/apiclient"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/wishlist"
)

// graceForLaunched is how long a freshly launched app may be missing from the
// wish list before this runner concludes it was not wanted after all.
const graceForLaunched = 2 * time.Minute

// wishes is this runner's copy of what should be running. Visitors are routed
// from the copy, never by asking Sprout, so a Sprout that is down or restarting
// takes no app with it.
type wishes struct {
	client *apiclient.Client
	store  *releaseStore
	file   string // the copy that survives a restart
	logger *slog.Logger
	pause  time.Duration
	now    func() time.Time

	mu        sync.Mutex
	list      wishlist.List
	byAddress map[address]wishlist.App
	launches  map[string]time.Time // by deployment ID; when protection ends, zero for never
	onChange  func()
	news      chan struct{} // wakes stock
}

type address struct{ workspace, application string }

func newWishes(client *apiclient.Client, store *releaseStore, file string, logger *slog.Logger, pause time.Duration) *wishes {
	return &wishes{client: client, store: store, file: file, logger: logger, pause: pause, now: time.Now, launches: map[string]time.Time{}, onChange: func() {}, news: make(chan struct{}, 1)}
}

// restore loads the copy an earlier run saved, and reports whether there was one.
func (w *wishes) restore() (bool, error) {
	raw, err := os.ReadFile(w.file)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var list wishlist.List
	if json.Unmarshal(raw, &list) != nil || list.Version == "" {
		return false, nil // unreadable: as good as none, Sprout has the original
	}
	w.adopt(list)
	return true, nil
}

// follow keeps the copy up to date until ctx ends (nil) or Sprout refuses the
// token (errRefused). With once, it returns after the first list.
func (w *wishes) follow(ctx context.Context, once bool) error {
	failures := 0
	for ctx.Err() == nil {
		w.mu.Lock()
		have := w.list.Version
		w.mu.Unlock()
		asking, cancel := context.WithTimeout(ctx, claimTimeout)
		list, err := w.client.Wishes(asking, have)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case refused(err):
			return errRefused
		case err != nil:
			w.logger.Warn("cannot ask Sprout which apps to serve; serving the ones already known", "error", err.Error())
			backoff(ctx, w.pause, failures)
			failures++
			continue
		case list != nil:
			w.adopt(*list)
			w.logger.Info("apps to serve", "count", len(list.Apps))
			if encoded, err := json.Marshal(list); err != nil || writeWhole(w.file, encoded) != nil {
				w.logger.Error("could not save the list of apps; after a restart this runner needs Sprout to serve them")
			}
			if err := w.prune(*list); err != nil {
				w.logger.Error("could not delete old releases", "error", err.Error())
			}
			if once {
				return nil
			}
		}
		failures = 0
	}
	return nil
}

func (w *wishes) adopt(list wishlist.List) {
	byAddress := make(map[address]wishlist.App, len(list.Apps))
	for _, app := range list.Apps {
		byAddress[address{app.Workspace, app.Application}] = app
	}
	w.mu.Lock()
	w.list, w.byAddress = list, byAddress
	for _, app := range list.Apps {
		// The list speaks for it from now on, including when it leaves the list.
		if until, launched := w.launches[app.DeploymentID]; launched && !until.IsZero() {
			delete(w.launches, app.DeploymentID)
		}
	}
	changed := w.onChange
	w.mu.Unlock()
	changed()
	select {
	case w.news <- struct{}{}:
	default:
	}
}

// stock downloads releases on the list that are not on disk yet, so that apps
// nobody has visited can still be served while Sprout is away. A visitor who
// needs one sooner does not wait for this.
func (w *wishes) stock(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-w.news:
		}
		w.mu.Lock()
		apps := w.list.Apps
		w.mu.Unlock()
		for _, app := range apps {
			if ctx.Err() != nil {
				return nil
			}
			if app.Lifecycle == "archived" || w.store.has(app.Artifact.SHA256) {
				continue
			}
			attempt, cancel := context.WithTimeout(ctx, transferTimeout)
			if _, err := w.store.Load(attempt, app.Artifact); err != nil && ctx.Err() == nil {
				// The next change, or the first visitor, tries again.
				w.logger.Warn("could not download a release ahead of time", "deployment_id", app.DeploymentID, "error", err.Error())
			}
			cancel()
		}
	}
}

func (w *wishes) prune(list wishlist.List) error {
	wanted := make(map[string]bool, len(list.Apps))
	for _, app := range list.Apps {
		wanted[app.Artifact.SHA256] = true
	}
	return w.store.prune(wanted)
}

// tell registers what to do after each change. It must not block.
func (w *wishes) tell(onChange func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onChange = onChange
}

// route implements runtime.Lookup.
func (w *wishes) route(_ context.Context, workspace, application string) (rt.Route, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	app, known := w.byAddress[address{workspace, application}]
	if !known {
		return rt.Route{}, rt.ErrNoApp
	}
	return app.Route(), nil
}

// desired implements runtime.DesiredSource: the wish list, plus launches it
// does not mention yet.
func (w *wishes) desired(context.Context) (rt.Desired, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var desired rt.Desired
	for _, app := range w.list.Apps {
		desired.Live = append(desired.Live, app.Route())
	}
	for id, until := range w.launches {
		if !until.IsZero() && w.now().After(until) {
			delete(w.launches, id)
			continue
		}
		desired.InProgress = append(desired.InProgress, id)
	}
	return desired, nil
}

// launching protects a release from cleanup while it is being launched.
func (w *wishes) launching(deploymentID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.launches[deploymentID] = time.Time{}
}

// launched ends that protection once the wish list had time to catch up.
func (w *wishes) launched(deploymentID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.launches[deploymentID] = w.now().Add(graceForLaunched)
}
