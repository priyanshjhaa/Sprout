// Package wishlist is how head office tells runners which applications should
// exist: not commands ("start this", "stop that") but the whole desired state,
// which a runner compares with what it has. A runner that missed ten changes
// needs only the latest list, and can keep serving from it when head office is
// away.
package wishlist

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/runtime"
)

// App is one application with a live release. It carries what serving visitors
// takes and nothing about the people who own it.
type App struct {
	Workspace     string              `json:"workspace"`   // slug
	Application   string              `json:"application"` // slug
	ApplicationID string              `json:"applicationId"`
	DeploymentID  string              `json:"deploymentId"`
	Runtime       string              `json:"runtime"`
	Lifecycle     string              `json:"lifecycle"`
	Artifact      artifact.Descriptor `json:"artifact"`
}

// Route is the app as the proxy and the supervisor know it.
func (a App) Route() runtime.Route {
	return runtime.Route{
		Release:   runtime.Release{ApplicationID: a.ApplicationID, DeploymentID: a.DeploymentID, Runtime: a.Runtime},
		Lifecycle: a.Lifecycle, Live: true, Artifact: a.Artifact,
	}
}

// List is every such application. Version changes whenever anything in it does.
type List struct {
	Version string `json:"version"`
	Apps    []App  `json:"apps"`
}

// ErrUnchanged means the list was still the caller's version at its deadline.
var ErrUnchanged = errors.New("the wish list has not changed")

// Feed serves the list from its source of truth, the database.
type Feed struct {
	read func(ctx context.Context) ([]App, error)

	mu      sync.Mutex
	changed chan struct{} // closed, and replaced, on every change
}

func NewFeed(read func(ctx context.Context) ([]App, error)) *Feed {
	return &Feed{read: read, changed: make(chan struct{})}
}

// Changed wakes everyone waiting for a new version. It never blocks. Missing a
// call only delays a change: every new Next reads the database again.
func (f *Feed) Changed() {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.changed)
	f.changed = make(chan struct{})
}

// Next returns the list as soon as its version is not have, or ErrUnchanged
// when ctx ends first.
func (f *Feed) Next(ctx context.Context, have string) (List, error) {
	for {
		// Take the signal before reading: a change that lands in between then
		// wakes this loop instead of being missed.
		f.mu.Lock()
		changed := f.changed
		f.mu.Unlock()
		apps, err := f.read(ctx)
		if ctx.Err() != nil {
			return List{}, ErrUnchanged
		}
		if err != nil {
			return List{}, err
		}
		list, err := versioned(apps)
		if err != nil || list.Version != have {
			return list, err
		}
		select {
		case <-ctx.Done():
			return List{}, ErrUnchanged
		case <-changed:
		}
	}
}

func versioned(apps []App) (List, error) {
	if apps == nil {
		apps = []App{}
	}
	encoded, err := json.Marshal(apps)
	if err != nil {
		return List{}, err
	}
	sum := sha256.Sum256(encoded)
	return List{Version: hex.EncodeToString(sum[:16]), Apps: apps}, nil
}
