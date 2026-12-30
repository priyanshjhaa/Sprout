package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
)

// releaseStore keeps the releases this runner serves on its own disk, so an app
// can wake, and a website be read, while Sprout is unreachable. Files are named
// by their SHA-256 and checked against it on every read: a damaged file is
// simply fetched again.
type releaseStore struct {
	directory string
	fetch     func(ctx context.Context, artifactID string) ([]byte, error)
}

var (
	sha256Name = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errDigest  = errors.New("the release does not match its checksum")
)

// graceForUnlisted keeps a file that is not on the wish list for a while: it
// may belong to a build that is about to go live.
const graceForUnlisted = time.Hour

func (s *releaseStore) path(sum string) string { return filepath.Join(s.directory, sum+".tar") }

// Load returns a release, from disk if possible.
func (s *releaseStore) Load(ctx context.Context, wanted artifact.Descriptor) ([]byte, error) {
	if archive, ok := s.held(wanted.SHA256); ok {
		return archive, nil
	}
	archive, err := s.fetch(ctx, wanted.ID)
	if err != nil {
		return nil, err
	}
	return archive, s.save(archive, wanted.SHA256)
}

// held returns the release with this checksum if an intact copy is on disk.
func (s *releaseStore) held(sum string) ([]byte, bool) {
	if !sha256Name.MatchString(sum) {
		return nil, false
	}
	file, err := os.Open(s.path(sum))
	if err != nil {
		return nil, false
	}
	defer file.Close()
	archive, err := io.ReadAll(io.LimitReader(file, source.MaxArtifactBytes+1))
	return archive, err == nil && digest(archive) == sum
}

// has reports whether a copy is on disk, without reading it.
func (s *releaseStore) has(sum string) bool {
	_, err := os.Stat(s.path(sum))
	return sha256Name.MatchString(sum) && err == nil
}

// save stores archive after checking it against sum.
func (s *releaseStore) save(archive []byte, sum string) error {
	if digest(archive) != sum {
		return errDigest
	}
	return writeWhole(s.path(sum), archive)
}

// prune deletes releases that are no longer wanted.
func (s *releaseStore) prune(wanted map[string]bool) error {
	entries, err := os.ReadDir(s.directory)
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		sum, isRelease := strings.CutSuffix(entry.Name(), ".tar")
		if !isRelease || !sha256Name.MatchString(sum) || wanted[sum] {
			continue
		}
		if info, err := entry.Info(); err != nil || time.Since(info.ModTime()) < graceForUnlisted {
			continue
		}
		failures = append(failures, os.Remove(s.path(sum)))
	}
	return errors.Join(failures...)
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// writeWhole replaces a file in one step, so a crash leaves the old content or
// the new, never half of either.
func writeWhole(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".partial-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, err = temporary.Write(data)
	if err = errors.Join(err, temporary.Sync(), temporary.Close()); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}
