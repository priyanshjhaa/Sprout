package runtime

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestJudgeNamesTheMissingRule(t *testing.T) {
	enforced := "0 113\n1 113\n2 113\n3 113\n4 timeout\n"
	if err := judge(enforced); err != nil {
		t.Fatalf("rules in force were rejected: %v", err)
	}
	for name, tc := range map[string]struct{ output, want string }{
		"no rules at all":       {"0 111\n1 111\n2 timeout\n3 timeout\n4 timeout\n", "this host"},
		"metadata reachable":    {"0 113\n1 ok\n2 113\n3 113\n4 timeout\n", "cloud metadata"},
		"email allowed":         {"0 113\n1 113\n2 113\n3 timeout\n4 timeout\n", "email port"},
		"web blocked too":       {"0 113\n1 113\n2 113\n3 113\n4 113\n", "web port"},
		"a result went missing": {"0 113\n1 113\n", "no result"},
		"nothing printed":       {"", "no result"},
	} {
		t.Run(name, func(t *testing.T) {
			err := judge(tc.output)
			if !errors.Is(err, ErrEgress) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an egress error naming %q", err, tc.want)
			}
		})
	}
}

func TestWebOnlyAppsGetSproutsResolvers(t *testing.T) {
	d, _ := NewDocker(testImage, testPythonImage)
	mount := "type=bind,src=/etc/sprout/resolv.conf,dst=/etc/resolv.conf,readonly"
	if slices.Contains(d.runArgs(testRelease), mount) {
		t.Fatal("an open-network app got the web-only resolver file")
	}
	d.WithEgress(EgressWebOnly)
	python := testRelease
	python.Runtime = RuntimePython
	for _, release := range []Release{testRelease, python} {
		args := d.runArgs(release)
		if !slices.Contains(args, mount) {
			t.Fatalf("%s app lacks the resolver file: %v", release.Runtime, args)
		}
		assertLockedDown(t, args)
	}
	if err := (&Docker{egress: EgressOpen}).CheckEgress(context.Background()); err != nil {
		t.Fatalf("an open network was checked: %v", err)
	}
}

// TestDockerEgressRulesAreInForce runs the startup check for real. It needs a
// Docker host with deploy/runner/sprout-egress applied, such as the Colima
// test VM: SPROUT_EGRESS_TEST=1 DOCKER_CONTEXT=colima-vps.
func TestDockerEgressRulesAreInForce(t *testing.T) {
	if os.Getenv("SPROUT_EGRESS_TEST") != "1" {
		t.Skip("set SPROUT_EGRESS_TEST=1 on a host with sprout-egress applied")
	}
	d, err := NewDocker(testImage, testPythonImage)
	if err != nil {
		t.Fatal(err)
	}
	d.WithSandbox(os.Getenv("SPROUT_CONTAINER_RUNTIME")).WithEgress(EgressWebOnly)
	if err := d.CheckEgress(context.Background()); err != nil {
		t.Fatal(err)
	}
}
