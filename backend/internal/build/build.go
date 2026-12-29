// Package build turns an uploaded source archive into a finished release:
// it works out what kind of app it is, checks the rules for that kind,
// downloads its locked packages and builds it in a sealed offline container.
//
// It knows nothing about deployments, storage or the database, because it runs
// in two places: inside the API process, or inside sprout-runner on a machine
// that must not be able to reach any of those.
package build

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/nodeapp"
	"github.com/priyanshjhaa/Sprout/backend/internal/npmfetch"
	"github.com/priyanshjhaa/Sprout/backend/internal/pypifetch"
	"github.com/priyanshjhaa/Sprout/backend/internal/pythonapp"
	rt "github.com/priyanshjhaa/Sprout/backend/internal/runtime"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
	"github.com/priyanshjhaa/Sprout/backend/internal/staticsite"
)

// Job is one source archive to build. ID is the deployment it belongs to.
type Job struct {
	ID     string
	Source []byte
}

// Output is a finished release: how to serve it, and its files as a tar.
type Output struct {
	Runtime string
	Archive []byte
}

// Failure is a failed build with a stable, user-safe code.
type Failure struct {
	Code string
	Err  error
}

func (f *Failure) Error() string { return f.Code }
func (f *Failure) Unwrap() error { return f.Err }

// NodeBuilder turns a prepared source tree into a bounded output archive.
// *nodeapp.Runner implements it; tests substitute a fake.
type NodeBuilder interface {
	// BuildFiles builds a server: dist/, package.json and node_modules.
	BuildFiles(ctx context.Context, files fs.FS) ([]byte, error)
	// BuildWebsite builds a project without a start script into a static
	// site archive of its dist/ folder.
	BuildWebsite(ctx context.Context, files fs.FS) ([]byte, error)
}

// PythonBuilder builds a Python app: its files with site-packages/ installed.
// *pythonapp.Runner implements it; tests substitute a fake.
type PythonBuilder interface {
	BuildFiles(ctx context.Context, files fs.FS) ([]byte, error)
}

// Builder builds on this machine.
type Builder struct {
	node   NodeBuilder
	python PythonBuilder
}

// New returns a Builder. python may be nil: Python apps are then refused.
func New(node NodeBuilder, python PythonBuilder) *Builder {
	return &Builder{node: node, python: python}
}

// timeout bounds one sealed build container.
const timeout = 3 * time.Minute

// ErrPackageCache means the package cache directory cannot be used.
var ErrPackageCache = errors.New("the package cache must be an absolute directory private to this user (0700)")

// NewDocker returns the real Builder: the pinned images, under the given
// container runtime, with packages cached in packageCache. The two registries
// share that directory: npm tarballs and Python wheels are named by different
// digests and cannot collide.
func NewDocker(packageCache, containerRuntime string) (*Builder, error) {
	packages, err := npmfetch.New(packageCache, npmfetch.BuildPlatform())
	if err != nil {
		return nil, ErrPackageCache
	}
	wheels, err := pypifetch.New(packageCache, pypifetch.BuildPlatform())
	if err != nil {
		return nil, ErrPackageCache
	}
	node, err := nodeapp.NewRunner(nodeapp.DefaultImage, timeout, packages)
	if err != nil {
		return nil, err
	}
	python, err := pythonapp.NewRunner(pythonapp.DefaultImage, timeout, wheels)
	if err != nil {
		return nil, err
	}
	return New(node.WithSandbox(containerRuntime), python.WithSandbox(containerRuntime)), nil
}

// Build builds job. inspected is called once, when the source has passed its
// checks and its kind is known, just before the build itself starts; an error
// from it stops the build and is returned unchanged.
func (b *Builder) Build(ctx context.Context, job Job, inspected func(runtime string) error) (Output, error) {
	var output Output
	// The prepared tree exists only inside this callback; it is removed when
	// the callback returns.
	_, err := source.WithArchive(ctx, bytes.NewReader(job.Source), func(ctx context.Context, files fs.FS) error {
		kind, build, err := b.inspect(ctx, files)
		if err != nil {
			return err
		}
		if err := inspected(kind); err != nil {
			return err
		}
		archive, err := build(ctx, files)
		output = Output{Runtime: kind, Archive: archive}
		return err
	})
	if err != nil {
		return Output{}, classify(err)
	}
	return output, nil
}

// inspect decides what the source is and checks the rules for that kind. A
// package.json makes it a Node app, a requirements.txt a Python app; anything
// else must be a static site.
func (b *Builder) inspect(ctx context.Context, files fs.FS) (string, func(context.Context, fs.FS) ([]byte, error), error) {
	switch _, err := fs.Stat(files, "package.json"); {
	case err == nil:
		if err := nodeapp.Validate(ctx, files); err != nil {
			return "", nil, err
		}
		// Without a start script the project builds a website: its dist/ is
		// served like a static site and no process runs.
		if nodeapp.IsWebsite(files) {
			return rt.RuntimeStatic, b.node.BuildWebsite, nil
		}
		return rt.RuntimeNode, b.node.BuildFiles, nil
	case pythonapp.IsPython(files):
		if err := pythonapp.Validate(ctx, files); err != nil {
			return "", nil, err
		}
		if b.python == nil {
			return "", nil, pythonapp.ErrImage
		}
		return rt.RuntimePython, b.python.BuildFiles, nil
	default:
		// A static site has nothing to build: its files are only packed.
		return rt.RuntimeStatic, staticsite.Pack, staticsite.Validate(ctx, files)
	}
}

// knownFailures are errors whose text is already a stable, user-safe code.
var knownFailures = []error{
	source.ErrInvalid, source.ErrLimit, source.ErrSensitive, source.ErrStorage, source.ErrCleanup,
	nodeapp.ErrContract, nodeapp.ErrImage, nodeapp.ErrDependencies, nodeapp.ErrInstall, nodeapp.ErrBuild,
	npmfetch.ErrUnavailable, npmfetch.ErrIntegrity, npmfetch.ErrTooLarge, npmfetch.ErrNotFound, npmfetch.ErrLockfile, npmfetch.ErrCache,
	nodeapp.ErrArtifact, nodeapp.ErrArtifactSize, nodeapp.ErrDocker, nodeapp.ErrCleanup,
	pythonapp.ErrImage, pythonapp.ErrDependencies, pythonapp.ErrInstall, pythonapp.ErrBuild,
	pythonapp.ErrArtifact, pythonapp.ErrArtifactSize, pythonapp.ErrDocker, pythonapp.ErrCleanup,
	pypifetch.ErrUnavailable, pypifetch.ErrIntegrity, pypifetch.ErrTooLarge, pypifetch.ErrNotFound, pypifetch.ErrNoWheel, pypifetch.ErrRequirements, pypifetch.ErrCache,
	staticsite.ErrContract,
}

// classify gives known failures their code. Anything else, including errors
// from inspected and cancellation, passes through for the caller to map.
func classify(err error) error {
	// A contract failure names the rule that failed (a stable, user-safe code).
	var contract *nodeapp.ContractError
	if errors.As(err, &contract) {
		return &Failure{Code: contract.Code, Err: err}
	}
	var python *pythonapp.ContractError
	if errors.As(err, &python) {
		return &Failure{Code: python.Code, Err: err}
	}
	for _, known := range knownFailures {
		if errors.Is(err, known) {
			return &Failure{Code: known.Error(), Err: err}
		}
	}
	return err
}
