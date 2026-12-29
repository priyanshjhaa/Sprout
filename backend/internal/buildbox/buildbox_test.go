package buildbox

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestArgsNameTheSandbox(t *testing.T) {
	plain := Box{Image: "node@sha256:x", Purpose: "test"}.args("n", "true")
	if slices.Contains(plain, "--runtime") {
		t.Fatal("a box with no sandbox chose a runtime")
	}
	args := Box{Image: "node@sha256:x", Purpose: "test", Sandbox: "runsc"}.args("n", "true")
	if args[0] != "run" || args[1] != "--runtime" || args[2] != "runsc" {
		t.Fatalf("%v", args[:3])
	}
	for _, want := range []string{"--network", "none", "--read-only", "ALL", "no-new-privileges"} {
		if !slices.Contains(args, want) {
			t.Errorf("the sandboxed box lost %q", want)
		}
	}
}

// A killed runner leaves its container behind; the next start removes it and
// nothing else.
func TestDockerSweep(t *testing.T) {
	if os.Getenv("SPROUT_DOCKER_TEST") != "1" {
		t.Skip("set SPROUT_DOCKER_TEST=1 to run the Docker sweep test")
	}
	left, other := namePrefix+"left-behind", "sprout-test-not-"+namePrefix+"x"
	for _, name := range []string{left, other} {
		// Any image will do: create makes the container without starting it.
		images, err := exec.Command("docker", "images", "--quiet", "--no-trunc").Output()
		if err != nil || len(strings.Fields(string(images))) == 0 {
			t.Skip("no local image to make a container from")
		}
		if out, err := exec.Command("docker", "create", "--name", name, strings.Fields(string(images))[0], "true").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", name).Run() })
	}
	if err := Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if exec.Command("docker", "container", "inspect", left).Run() == nil {
		t.Error("the leftover build container survived")
	}
	if exec.Command("docker", "container", "inspect", other).Run() != nil {
		t.Error("a container that is not a build was removed")
	}
}
