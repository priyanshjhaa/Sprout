// Package sandbox names the container runtime that walls untrusted code off
// from the host's kernel, and checks that the Docker host really has it.
//
// Docker's default runtime, runc, lets every container talk to the host's
// one kernel; a kernel bug is then a way out of every container at once.
// gVisor's runsc puts a user-space kernel in front of each container, so the
// host kernel sees only a small set of requests from gVisor itself. Sprout
// names the runtime on every container it starts instead of relying on the
// daemon's default-runtime setting: a reset daemon config would otherwise
// silently drop the wall while everything kept working.
package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strconv"
	"time"
)

const (
	// Runc is Docker's default runtime: namespaces over the shared kernel.
	Runc = "runc"
	// GVisor is gVisor's runtime, as registered by `runsc install`.
	GVisor = "runsc"
)

var (
	// ErrUnknown means a runtime other than runc or runsc was asked for.
	ErrUnknown = errors.New("container runtime must be runc or runsc")
	// ErrMissing means the Docker host does not offer the runtime.
	ErrMissing = errors.New("container runtime not installed on the Docker host")
)

// Parse reads a configured runtime name. Empty means runc.
func Parse(value string) (string, error) {
	switch value {
	case "", Runc:
		return Runc, nil
	case GVisor:
		return GVisor, nil
	}
	return "", ErrUnknown
}

// Args are the `docker run` arguments that select runtime. An empty name
// adds nothing, which leaves the choice to the daemon; tests use that.
func Args(runtime string) []string {
	if runtime == "" {
		return nil
	}
	return []string{"--runtime", runtime}
}

// gVisor's own threads run inside the container's process limit: about 30
// while idle, plus about two for each process the application starts
// (measured with runsc release-20261123). Under runc only the application's
// processes count.
const (
	gvisorBaseThreads       = 32
	gvisorThreadsPerProcess = 2
)

// Pids is the --pids-limit that gives the code inside a container room for
// processes of its own under runtime. Callers say what the code needs; the
// runtime's own overhead is added here, so the limit means the same thing
// whichever wall is in use.
func Pids(runtime string, processes int) string {
	if runtime == GVisor {
		processes = gvisorBaseThreads + gvisorThreadsPerProcess*processes
	}
	return strconv.Itoa(processes)
}

// Require fails unless the Docker host lists runtime. Sprout calls it once
// at startup, so a missing gVisor stops the API instead of every build.
func Require(ctx context.Context, runtime string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	command := exec.CommandContext(ctx, "docker", "info", "--format", "{{json .Runtimes}}")
	command.Stdout = &out
	if err := command.Run(); err != nil {
		return errors.Join(ErrMissing, err)
	}
	return check(out.Bytes(), runtime)
}

func check(runtimes []byte, runtime string) error {
	var listed map[string]json.RawMessage
	if err := json.Unmarshal(runtimes, &listed); err != nil {
		return errors.Join(ErrMissing, err)
	}
	if _, ok := listed[runtime]; !ok {
		return ErrMissing
	}
	return nil
}
