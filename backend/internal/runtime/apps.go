package runtime

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// Apps runs and serves applications on this machine: the supervisor that wakes
// and stops them, and the proxy visitors reach them through. The API uses it
// when it runs apps itself; otherwise sprout-runner does.
type Apps struct {
	driver     Driver
	supervisor *Supervisor
	proxy      *Proxy
	logger     *slog.Logger
}

// StartApps clears what an earlier process left behind and starts supervising.
// Applications do not survive a restart: their containers are removed, along
// with release files desired does not list as live. Live ones start on demand.
func StartApps(ctx context.Context, driver Driver, domain string, lookup Lookup, desired DesiredSource, artifacts ArtifactLoader, logger *slog.Logger) (*Apps, error) {
	supervisor, err := NewSupervisor(driver, artifacts, logger, MaxRunning)
	if err != nil {
		return nil, err
	}
	proxy, err := NewProxy(domain, lookup, supervisor, artifacts, logger)
	if err != nil {
		return nil, err
	}
	cleaning, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	wanted, err := desired(cleaning)
	if err != nil {
		return nil, err
	}
	live := make(map[string]bool, len(wanted.Live))
	for _, route := range wanted.Live {
		live[route.Release.DeploymentID] = true
	}
	removed, err := CleanupStale(cleaning, driver, live)
	if err != nil {
		// One leftover that will not go must not keep every app offline. The
		// reconciler looks for the same leftovers and keeps trying.
		logger.Warn("some leftovers could not be removed yet", "error", err.Error())
	}
	logger.Info("runtime cleaned", "removed", removed)
	supervisor.StartReconciler(desired, DefaultReconcileInterval, DefaultIdleTimeout)
	supervisor.Kick()
	return &Apps{driver: driver, supervisor: supervisor, proxy: proxy, logger: logger}, nil
}

// Kick applies a change in what should run now instead of at the next check.
func (a *Apps) Kick() { a.supervisor.Kick() }

// Server is the public listener's server.
func (a *Apps) Server(address string) *http.Server { return a.proxy.NewServer(address) }

// Close joins starts in progress and stops every application.
func (a *Apps) Close() {
	a.supervisor.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := StopAll(ctx, a.driver); err != nil {
		a.logger.Error("running applications could not all be stopped; startup cleanup will remove them")
	}
}
