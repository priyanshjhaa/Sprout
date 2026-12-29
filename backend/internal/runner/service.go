// Package runner is head office's record of the machines that build and run
// applications: which exist, how one proves who it is, and how it is shut
// out. A runner belongs to whoever operates Sprout, never to a workspace.
package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"regexp"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/secret"
)

// Prefix marks runner tokens, so a leaked one is recognisable and cannot be
// mistaken for a person's access token (sprout_pat_).
const Prefix = "sprout_run_"

var namePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

const maxName = 63

var (
	ErrInvalidName     = errors.New("a runner name is up to 63 lowercase letters, digits and single hyphens, such as vps-1")
	ErrNameTaken       = errors.New("a runner with that name already exists; revoke it first, or pick another name")
	ErrNotFound        = errors.New("no active runner has that name")
	ErrUnauthenticated = errors.New("runner token is not valid")
)

// Runner is what may be shown about a runner: never its token or the hash.
type Runner struct {
	ID         string
	Name       string
	Hint       string // the end of the token, to match it to a machine
	CreatedAt  time.Time
	LastSeenAt *time.Time
	RevokedAt  *time.Time
}

// Identity is who an authenticated request comes from.
type Identity struct{ ID, Name string }

type Repository interface {
	// Insert returns ErrNameTaken when an active runner has the name.
	Insert(ctx context.Context, name, hash, hint string) (Runner, error)
	List(ctx context.Context) ([]Runner, error)
	// Revoke reports whether an active runner was revoked.
	Revoke(ctx context.Context, name string) (bool, error)
	// FindByHash returns ErrNotFound for unknown and revoked runners alike.
	FindByHash(ctx context.Context, hash string) (Identity, error)
	Touch(ctx context.Context, id string) error
}

type Service struct {
	repository Repository
	random     io.Reader
}

func NewService(repository Repository) *Service {
	return &Service{repository: repository, random: rand.Reader}
}

// Add registers a runner and returns its token, which is not recoverable
// later: only the hash is stored.
func (s *Service) Add(ctx context.Context, name string) (Runner, string, error) {
	if len(name) > maxName || !namePattern.MatchString(name) {
		return Runner{}, "", ErrInvalidName
	}
	token, err := secret.New(s.random, Prefix)
	if err != nil {
		return Runner{}, "", err
	}
	added, err := s.repository.Insert(ctx, name, secret.Hash(token), secret.Hint(token))
	if err != nil {
		return Runner{}, "", err
	}
	return added, token, nil
}

func (s *Service) List(ctx context.Context) ([]Runner, error) { return s.repository.List(ctx) }

// Revoke shuts a runner out from its next request on. Its name is free again
// afterwards, but the row stays as history.
func (s *Service) Revoke(ctx context.Context, name string) error {
	revoked, err := s.repository.Revoke(ctx, name)
	if err != nil {
		return err
	}
	if !revoked {
		return ErrNotFound
	}
	return nil
}

// Authenticate names the runner a presented token belongs to. An
// infrastructure failure is returned as itself, never as ErrUnauthenticated:
// a runner must keep retrying through a database outage, but stop when told
// its token is bad.
func (s *Service) Authenticate(ctx context.Context, presented string) (Identity, error) {
	if !secret.WellFormed(Prefix, presented) {
		return Identity{}, ErrUnauthenticated
	}
	found, err := s.repository.FindByHash(ctx, secret.Hash(presented))
	if errors.Is(err, ErrNotFound) {
		return Identity{}, ErrUnauthenticated
	}
	if err != nil {
		return Identity{}, err
	}
	// "Last seen" is informational: failing to record it must not fail the request.
	_ = s.repository.Touch(ctx, found.ID)
	return found, nil
}
