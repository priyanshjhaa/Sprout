package sandbox

import (
	"errors"
	"slices"
	"testing"
)

func TestParse(t *testing.T) {
	for value, want := range map[string]string{"": Runc, "runc": Runc, "runsc": GVisor} {
		if got, err := Parse(value); err != nil || got != want {
			t.Errorf("%q: %q %v", value, got, err)
		}
	}
	for _, value := range []string{"gvisor", "kata", "RUNSC", " runsc"} {
		if _, err := Parse(value); !errors.Is(err, ErrUnknown) {
			t.Errorf("%q was accepted", value)
		}
	}
}

func TestArgs(t *testing.T) {
	if Args("") != nil {
		t.Error("an empty runtime added arguments")
	}
	if got := Args(GVisor); !slices.Equal(got, []string{"--runtime", "runsc"}) {
		t.Errorf("%v", got)
	}
}

func TestCheckReadsDockerInfo(t *testing.T) {
	info := []byte(`{"io.containerd.runc.v2":{"path":"runc"},"runc":{"path":"runc"},"runsc":{"path":"/usr/bin/runsc"}}`)
	if err := check(info, GVisor); err != nil {
		t.Fatal(err)
	}
	if err := check([]byte(`{"runc":{"path":"runc"}}`), GVisor); !errors.Is(err, ErrMissing) {
		t.Fatalf("a host without gVisor passed: %v", err)
	}
	if err := check([]byte(`not json`), Runc); !errors.Is(err, ErrMissing) {
		t.Fatalf("garbage passed: %v", err)
	}
}

func TestPidsAddGVisorsOwnThreads(t *testing.T) {
	if got := Pids(Runc, 64); got != "64" {
		t.Errorf("runc: %s", got)
	}
	if got := Pids("", 64); got != "64" {
		t.Errorf("unset: %s", got)
	}
	if got := Pids(GVisor, 64); got != "160" {
		t.Errorf("gVisor: %s", got)
	}
}
