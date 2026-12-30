package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/staticsite"
	"github.com/priyanshjhaa/Sprout/backend/internal/wishlist"
)

func (o *office) launch(ctx context.Context, archive []byte, sum string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var stages []string
	err := o.queue.Launch(ctx, rt.Release{ApplicationID: "a1", DeploymentID: "d1", Runtime: "node"}, artifact.Descriptor{SHA256: sum}, archive, func(stage string) error {
		stages = append(stages, stage)
		return nil
	})
	return stages, err
}

func TestRunnerLaunchesARelease(t *testing.T) {
	o := newOffice(t)
	w := o.worker(t, succeed)
	host := w.driver.(*fakeHost)
	start(t, w.run)
	o.flaky.Store(4)
	release := []byte("release")
	stages, err := o.launch(t.Context(), release, digest(release))
	if err != nil || fmt.Sprint(stages) != "[release health_check]" || !host.has(&host.running, "d1") {
		t.Fatalf("%v, stages %v", err, stages)
	}
	// It is not on the wish list yet, and must not be cleaned up for that.
	soonTrue(t, "the end of the launch", func() bool {
		w.wishes.mu.Lock()
		defer w.wishes.mu.Unlock()
		return !w.wishes.launches["d1"].IsZero()
	})
	if desired, _ := w.wishes.desired(t.Context()); len(desired.InProgress) != 1 || desired.InProgress[0] != "d1" {
		t.Fatalf("a freshly launched app is not protected: %v", desired.InProgress)
	}
	w.wishes.mu.Lock()
	w.wishes.now = func() time.Time { return time.Now().Add(graceForLaunched + time.Minute) }
	w.wishes.mu.Unlock()
	if desired, _ := w.wishes.desired(t.Context()); len(desired.InProgress) != 0 {
		t.Fatal("an app nobody wished for is protected forever")
	}
}

func TestAFailedLaunchIsReportedAndRemoved(t *testing.T) {
	release := []byte("release")
	for want, spoil := range map[string]func(*worker){
		"release_failed":      func(w *worker) { w.driver.(*fakeHost).startErr = rt.ErrStart },
		"runtime_unavailable": func(w *worker) { w.driver.(*fakeHost).startErr = rt.ErrUnavailable },
		"health_check_failed": func(w *worker) { w.healthy = func(context.Context, string) error { return errors.New("no answer") } },
	} {
		o := newOffice(t)
		w := o.worker(t, succeed)
		spoil(w)
		start(t, w.run)
		host := w.driver.(*fakeHost)
		if _, err := o.launch(t.Context(), release, digest(release)); !failedWith(err, want) || host.has(&host.files, "d1") {
			t.Errorf("%v, want %s; files left: %v", err, want, host.has(&host.files, "d1"))
		}
	}
	// A release that is not the one Sprout recorded must never run.
	o := newOffice(t)
	w := o.worker(t, succeed)
	start(t, w.run)
	if _, err := o.launch(t.Context(), release, digest([]byte("another"))); !failedWith(err, "provision_failed") {
		t.Fatal(err)
	}
}

func soonTrue(t *testing.T, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !check(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

func visit(apps http.Handler, host string) (int, string) {
	request := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	response := httptest.NewRecorder()
	apps.ServeHTTP(response, request)
	return response.Code, response.Body.String()
}

// The promise this whole design makes: apps outlive the machine that manages
// them. Everything here is real except Docker.
func TestVisitorsAreServedWhileSproutIsAway(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a server app") }))
	defer app.Close()
	site, err := staticsite.Pack(t.Context(), fstest.MapFS{"index.html": {Data: []byte("a website")}})
	if err != nil {
		t.Fatal(err)
	}
	o := newOffice(t)
	server := wishlist.App{Workspace: "acme", Application: "shop", ApplicationID: "a1", DeploymentID: "d1", Runtime: "node", Lifecycle: "active",
		Artifact: artifact.Descriptor{ID: "server", SHA256: digest([]byte("files")), Size: 5}}
	website := wishlist.App{Workspace: "acme", Application: "site", ApplicationID: "a2", DeploymentID: "d2", Runtime: "static", Lifecycle: "active",
		Artifact: artifact.Descriptor{ID: "site", SHA256: digest(site), Size: int64(len(site))}}
	o.releases = map[string][]byte{"server": []byte("files"), "site": site}
	o.wish(server, website)

	directory := t.TempDir()
	host := &fakeHost{endpoint: strings.TrimPrefix(app.URL, "http://"), files: map[string]bool{}, running: map[string]bool{}}
	serveFrom := func(w *wishes) (http.Handler, func()) {
		apps, err := rt.StartApps(t.Context(), host, "localhost", w.route, w.desired, w.store, w.logger)
		if err != nil {
			t.Fatal(err)
		}
		w.tell(apps.Kick)
		return apps.Server("").Handler, apps.Close
	}
	w := o.wishes(t, directory)
	if err := w.follow(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	stop, _ := start(t, w.stock)
	soonTrue(t, "stocking both releases", func() bool { return w.store.has(server.Artifact.SHA256) && w.store.has(website.Artifact.SHA256) })
	stop()

	// Sprout goes away, and then the runner restarts too.
	o.flaky.Store(1 << 30)
	w = o.wishes(t, directory)
	if restored, err := w.restore(); err != nil || !restored {
		t.Fatalf("restored %v, %v", restored, err)
	}
	handler, closeApps := serveFrom(w)
	defer closeApps()
	following, _ := start(t, func(ctx context.Context) error { return w.follow(ctx, false) })
	defer following()
	for host, want := range map[string]string{"shop.acme.localhost": "a server app", "site.acme.localhost": "a website"} {
		if status, body := visit(handler, host); status != 200 || body != want {
			t.Errorf("%s while Sprout is away: %d %q", host, status, body)
		}
	}

	// Sprout returns with one app paused and the other gone.
	server.Lifecycle = "paused"
	o.wish(server)
	o.flaky.Store(0)
	soonTrue(t, "pausing the app", func() bool {
		status, body := visit(handler, "shop.acme.localhost")
		return status == 503 && strings.Contains(body, "paused")
	})
	soonTrue(t, "removing the site", func() bool { status, _ := visit(handler, "site.acme.localhost"); return status == 404 })
	soonTrue(t, "stopping the container", func() bool { return !host.has(&host.running, "d1") })
}

func TestStoreNeverReturnsADamagedRelease(t *testing.T) {
	fetches := 0
	good := []byte("the release")
	store := &releaseStore{directory: t.TempDir(), fetch: func(context.Context, string) ([]byte, error) { fetches++; return good, nil }}
	wanted := artifact.Descriptor{ID: "x", SHA256: digest(good)}
	for range 2 {
		if archive, err := store.Load(t.Context(), wanted); err != nil || string(archive) != string(good) || fetches != 1 {
			t.Fatalf("%q, %v after %d fetches", archive, err, fetches)
		}
	}
	if err := os.WriteFile(store.path(wanted.SHA256), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if archive, err := store.Load(t.Context(), wanted); err != nil || string(archive) != string(good) || fetches != 2 {
		t.Fatalf("%q, %v after %d fetches", archive, err, fetches)
	}
	good = []byte("something else entirely")
	if _, err := store.Load(t.Context(), artifact.Descriptor{ID: "x", SHA256: strings.Repeat("a", 64)}); !errors.Is(err, errDigest) {
		t.Fatal(err)
	}
	if _, ok := store.held("../../etc/passwd"); ok {
		t.Fatal("a name that is not a checksum was opened")
	}
}

func TestPruneKeepsWantedAndRecentReleases(t *testing.T) {
	store := &releaseStore{directory: t.TempDir()}
	add := func(content string, age time.Duration) string {
		sum := digest([]byte(content))
		if err := store.save([]byte(content), sum); err != nil {
			t.Fatal(err)
		}
		then := time.Now().Add(-age)
		if err := os.Chtimes(store.path(sum), then, then); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	wanted, recent, old := add("wanted", 48*time.Hour), add("recent", time.Minute), add("old", 48*time.Hour)
	other := filepath.Join(store.directory, "notes.txt")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.prune(map[string]bool{wanted: true}); err != nil {
		t.Fatal(err)
	}
	if !store.has(wanted) || !store.has(recent) || store.has(old) {
		t.Fatal("pruned the wrong releases")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("removed a file that is not a release")
	}
}
