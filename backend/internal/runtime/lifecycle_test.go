package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type inventoryDriver struct {
	Driver
	inventory     Inventory
	stopped, gone []Release
}

func (d *inventoryDriver) List(context.Context) (Inventory, error) { return d.inventory, nil }
func (d *inventoryDriver) Stop(_ context.Context, r Release) error {
	d.stopped = append(d.stopped, r)
	return nil
}
func (d *inventoryDriver) Destroy(_ context.Context, r Release) error {
	d.gone = append(d.gone, r)
	return nil
}

func TestCleanupStaleKeepsOnlyLiveReleaseFiles(t *testing.T) {
	live := Release{ApplicationID: testRelease.ApplicationID, DeploymentID: "33333333-3333-4333-8333-333333333333"}
	d := &inventoryDriver{inventory: Inventory{Containers: []Release{testRelease, live}, Releases: []Release{testRelease, live}}}
	removed, err := CleanupStale(context.Background(), d, map[string]bool{live.DeploymentID: true})
	if err != nil || removed != 3 {
		t.Fatalf("removed %d: %v", removed, err)
	}
	if !slices.Equal(d.stopped, []Release{testRelease, live}) {
		t.Fatalf("every container must stop, got %v", d.stopped)
	}
	if !slices.Equal(d.gone, []Release{testRelease}) {
		t.Fatalf("only the non-live release is destroyed, got %v", d.gone)
	}
	d.stopped = nil
	if err := StopAll(context.Background(), d); err != nil || len(d.stopped) != 2 {
		t.Fatalf("StopAll stopped %v: %v", d.stopped, err)
	}
}

// stuckDriver cannot remove one leftover container.
type stuckDriver struct {
	inventoryDriver
}

func (d *stuckDriver) Stop(context.Context, Release) error { return ErrUnavailable }

func TestAppsStartEvenIfALeftoverCannotBeRemoved(t *testing.T) {
	d := &stuckDriver{inventoryDriver{inventory: Inventory{Containers: []Release{testRelease}}}}
	nothing := func(context.Context) (Desired, error) { return Desired{}, nil }
	lookup := func(context.Context, string, string) (Route, error) { return Route{}, errors.New("unused") }
	apps, err := StartApps(context.Background(), d, "localhost", lookup, nothing, staticArtifacts{}, testLogger())
	if err != nil {
		t.Fatalf("one stuck container kept every app offline: %v", err)
	}
	apps.Close()
}

// fakeDocker puts a docker command on PATH that says each line once, in
// order, failing every time.
func fakeDocker(t *testing.T, says ...string) (calls func() int) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
echo x >> "` + dir + `/calls"
n=$(wc -l < "` + dir + `/calls" | tr -d ' ')
cat "` + dir + `/say$n" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for i, line := range says {
		if err := os.WriteFile(filepath.Join(dir, "say"+string(rune('1'+i))), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return func() int { data, _ := os.ReadFile(filepath.Join(dir, "calls")); return len(data) / 2 }
}

// A runner that was killed can leave Docker still removing a container. Its
// replacement asks for the same removal, which Docker refuses until it is done.
func TestRemovalAlreadyUnderWayIsWaitedOut(t *testing.T) {
	busy := "Error response from daemon: removal of container x is already in progress"
	calls := fakeDocker(t, busy, busy, "Error response from daemon: No such container: x")
	if err := removeIfPresent(context.Background(), "container", "x"); err != nil || calls() != 3 {
		t.Fatalf("err=%v after %d calls, want success on the third", err, calls())
	}
	calls = fakeDocker(t, "Cannot connect to the Docker daemon")
	if err := removeIfPresent(context.Background(), "container", "x"); !errors.Is(err, ErrUnavailable) || calls() != 1 {
		t.Fatalf("err=%v after %d calls, want an immediate failure", err, calls())
	}
}
