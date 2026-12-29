package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/runner"
)

type fakeRunners struct {
	all     []runner.Runner
	revoked string
	err     error
}

const fakeToken = "sprout_run_secretsecretwxyz"

func (f *fakeRunners) Add(_ context.Context, name string) (runner.Runner, string, error) {
	return runner.Runner{Name: name, Hint: "wxyz"}, fakeToken, f.err
}
func (f *fakeRunners) List(context.Context) ([]runner.Runner, error) { return f.all, f.err }
func (f *fakeRunners) Revoke(_ context.Context, name string) error {
	f.revoked = name
	return f.err
}

func TestAddPrintsOnlyTheTokenOnStdout(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"runner", "add", "vps-1"}, &fakeRunners{}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != fakeToken+"\n" {
		t.Fatalf("stdout = %q, want the token alone", stdout.String())
	}
	if strings.Contains(stderr.String(), fakeToken) || !strings.Contains(stderr.String(), "vps-1") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAddSaysWhatToDoWhenTheTokenIsLost(t *testing.T) {
	err := run(context.Background(), []string{"runner", "add", "vps-1"}, &fakeRunners{}, brokenPipe{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "revoke vps-1") {
		t.Fatalf("err = %v", err)
	}
}

func TestListAndRevoke(t *testing.T) {
	now := time.Now()
	fake := &fakeRunners{all: []runner.Runner{
		{Name: "vps-1", Hint: "aaaa", CreatedAt: now, LastSeenAt: &now},
		{Name: "old", Hint: "bbbb", CreatedAt: now, RevokedAt: &now},
	}}
	var stdout, stderr bytes.Buffer
	if err := run(context.Background(), []string{"runner", "list"}, fake, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "active") || !strings.Contains(lines[2], "revoked") || !strings.Contains(lines[2], "never") {
		t.Fatalf("list:\n%s", stdout.String())
	}
	if err := run(context.Background(), []string{"runner", "revoke", "vps-1"}, fake, &stdout, &stderr); err != nil || fake.revoked != "vps-1" {
		t.Fatalf("revoked %q, %v", fake.revoked, err)
	}
	fake.err = runner.ErrNotFound
	if err := run(context.Background(), []string{"runner", "revoke", "nobody"}, fake, &stdout, &stderr); !errors.Is(err, runner.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"runner"}, {"runner", "add"}, {"runner", "add", "a", "b"}, {"runner", "list", "x"}, {"runner", "drop", "a"}, {"user", "add", "a"}} {
		if err := checkUsage(args); !errors.Is(err, errUsage) {
			t.Errorf("%v was accepted", args)
		}
	}
}
