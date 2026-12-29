package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/priyanshjhaa/Sprout/backend/internal/database/dbgen"
)

// stubRepository answers lookups and fails the test on anything else.
type stubRepository struct {
	Repository
	lookups  int
	found    Identity
	findErr  error
	touchErr error
}

func (r *stubRepository) FindByHash(context.Context, string) (Identity, error) {
	r.lookups++
	return r.found, r.findErr
}
func (r *stubRepository) Touch(context.Context, string) error { return r.touchErr }

func TestAuthenticateTellsBadTokensFromOutages(t *testing.T) {
	ctx := context.Background()
	good := Prefix + strings.Repeat("a", 52)
	repo := &stubRepository{}
	service := NewService(repo)

	for _, bad := range []string{"", Prefix, good + "a", "sprout_pat_" + strings.Repeat("a", 52)} {
		if _, err := service.Authenticate(ctx, bad); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if repo.lookups != 0 {
		t.Fatal("a malformed token reached the database")
	}

	repo.findErr = ErrNotFound
	if _, err := service.Authenticate(ctx, good); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("unknown token: %v", err)
	}
	repo.findErr = errors.New("database down")
	if _, err := service.Authenticate(ctx, good); err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("an outage was reported as a bad token: %v", err)
	}
	repo.findErr, repo.found, repo.touchErr = nil, Identity{ID: "r1", Name: "vps-1"}, errors.New("cannot stamp")
	if got, err := service.Authenticate(ctx, good); err != nil || got.Name != "vps-1" {
		t.Fatalf("a failed last-seen stamp failed the request: %+v %v", got, err)
	}
}

func TestAddValidatesTheName(t *testing.T) {
	service := NewService(&stubRepository{}) // Insert would panic
	for _, bad := range []string{"", "VPS", "vps 1", "-vps", "vps-", "vps--1", "vps\n", strings.Repeat("a", 64)} {
		if _, _, err := service.Add(context.Background(), bad); !errors.Is(err, ErrInvalidName) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// Everything that changes the database runs in a transaction that is rolled back.
func TestRunnerLifecycleAgainstPostgreSQL(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	service := NewService(NewSQLRepository(dbgen.New(tx)))
	name := fmt.Sprintf("test-%d", time.Now().UnixNano())

	added, token, err := service.Add(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if added.LastSeenAt != nil || added.RevokedAt != nil || !strings.HasSuffix(token, added.Hint) {
		t.Fatalf("added = %+v", added)
	}
	var stored string
	if err := tx.QueryRow(ctx, `SELECT row_to_json(runners)::text FROM runners WHERE id = $1::uuid`, added.ID).Scan(&stored); err != nil || strings.Contains(stored, token) {
		t.Fatalf("the token itself is in the table (%v)", err)
	}

	if got, err := service.Authenticate(ctx, token); err != nil || got != (Identity{ID: added.ID, Name: name}) {
		t.Fatalf("authenticate: %+v %v", got, err)
	}
	find := func(id string) Runner {
		t.Helper()
		all, err := service.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range all {
			if item.ID == id {
				return item
			}
		}
		t.Fatalf("runner %s is not listed", id)
		return Runner{}
	}
	if find(added.ID).LastSeenAt == nil {
		t.Fatal("last seen was not recorded")
	}

	// A savepoint, because a failed insert aborts the surrounding transaction.
	nested, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewService(NewSQLRepository(dbgen.New(nested))).Add(ctx, name); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("duplicate name: %v", err)
	}
	if err := nested.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	if err := service.Revoke(ctx, name); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authenticate(ctx, token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("a revoked runner authenticated: %v", err)
	}
	if err := service.Revoke(ctx, name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}

	// The name can be reused; the old machine stays in the history, shut out.
	replacement, newToken, err := service.Add(ctx, name)
	if err != nil || replacement.ID == added.ID {
		t.Fatalf("replacement: %+v %v", replacement, err)
	}
	if _, err := service.Authenticate(ctx, newToken); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authenticate(ctx, token); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("the old token came back with the name: %v", err)
	}
	if find(added.ID).RevokedAt == nil {
		t.Fatal("the revoked runner lost its history")
	}
}
