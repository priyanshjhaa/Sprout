package buildjob

import (
	"context"
	"log/slog"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
)

// LocalHost runs apps on this machine, through the runtime driver.
type LocalHost struct {
	driver  rt.Driver
	healthy rt.HealthCheck
	logger  *slog.Logger
}

func NewLocalHost(driver rt.Driver, healthy rt.HealthCheck, logger *slog.Logger) *LocalHost {
	return &LocalHost{driver: driver, healthy: healthy, logger: logger}
}

func (h *LocalHost) Launch(ctx context.Context, release rt.Release, _ artifact.Descriptor, archive []byte, stage func(string) error) error {
	return rt.Launch(ctx, h.driver, h.healthy, release, archive, stage)
}

// Settle removes the release if it did not go live, and otherwise the
// application's earlier ones.
func (h *LocalHost) Settle(ctx context.Context, release rt.Release, keep bool) {
	if keep {
		h.retireSuperseded(ctx, release)
	} else if err := h.driver.Destroy(ctx, release); err != nil {
		// The startup cleanup reclaims anything left here.
		h.logger.Error("release cleanup failed", "deployment_id", release.DeploymentID)
	}
}

// retireSuperseded stops the application's previous releases now that this one
// is live. Their artifacts stay, so they remain candidates for rollback.
func (h *LocalHost) retireSuperseded(ctx context.Context, live rt.Release) {
	inventory, err := h.driver.List(ctx)
	if err != nil {
		h.logger.Error("could not list superseded releases", "deployment_id", live.DeploymentID)
		return
	}
	seen := map[string]bool{live.DeploymentID: true}
	for _, old := range append(inventory.Containers, inventory.Releases...) {
		if old.ApplicationID != live.ApplicationID || seen[old.DeploymentID] {
			continue
		}
		seen[old.DeploymentID] = true
		if err := h.driver.Destroy(ctx, old); err != nil {
			h.logger.Error("superseded release cleanup failed", "deployment_id", old.DeploymentID)
		}
	}
}
