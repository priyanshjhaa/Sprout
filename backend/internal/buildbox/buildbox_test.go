package buildbox

import (
	"slices"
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
