package wishlist

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestNextWaitsForAChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lifecycle atomic.Value
		lifecycle.Store("active")
		feed := NewFeed(func(context.Context) ([]App, error) {
			return []App{{Application: "shop", Lifecycle: lifecycle.Load().(string)}}, nil
		})
		first, err := feed.Next(t.Context(), "")
		if err != nil || first.Version == "" || len(first.Apps) != 1 {
			t.Fatalf("%+v, %v", first, err)
		}
		hold, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		go func() {
			time.Sleep(time.Second)
			feed.Changed() // about something the list does not show
			time.Sleep(time.Second)
			lifecycle.Store("paused")
			feed.Changed()
		}()
		started := time.Now()
		second, err := feed.Next(hold, first.Version)
		if err != nil || second.Apps[0].Lifecycle != "paused" || second.Version == first.Version || time.Since(started) != 2*time.Second {
			t.Fatalf("%+v, %v after %s", second, err, time.Since(started))
		}
		if _, err := feed.Next(hold, second.Version); !errors.Is(err, ErrUnchanged) {
			t.Fatal(err)
		}
	})
}

// "The database is down" must never look like "there are no apps": a runner
// would stop every one of them.
func TestAnOutageIsNotAnEmptyList(t *testing.T) {
	down := errors.New("database down")
	feed := NewFeed(func(context.Context) ([]App, error) { return nil, down })
	if _, err := feed.Next(t.Context(), ""); !errors.Is(err, down) {
		t.Fatal(err)
	}
	empty, err := NewFeed(func(context.Context) ([]App, error) { return nil, nil }).Next(t.Context(), "")
	if err != nil || empty.Version == "" || empty.Apps == nil {
		t.Fatalf("%+v, %v", empty, err)
	}
}
