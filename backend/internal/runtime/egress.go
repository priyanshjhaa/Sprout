package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/sandbox"
)

// Egress policies: what an application may reach on the network.
const (
	// EgressOpen leaves outbound traffic alone. For development machines.
	EgressOpen = "open"
	// EgressWebOnly expects the host's firewall (deploy/runner/sprout-egress)
	// to allow only web ports and two DNS resolvers, and checks it does.
	EgressWebOnly = "web-only"
	// ResolvConf is the resolver file sprout-egress writes on the Docker
	// host. Web-only apps get it as their /etc/resolv.conf.
	ResolvConf = "/etc/sprout/resolv.conf"
)

// ErrEgress means the host's firewall is not enforcing the web-only policy.
var ErrEgress = errors.New("runtime_egress_rules_missing")

// WithEgress sets the network policy for applications and returns d.
func (d *Docker) WithEgress(policy string) *Docker {
	d.egress = policy
	return d
}

// egressProbe is one connection the startup check attempts from the app network.
// The firewall rejects forbidden traffic with ICMP "administratively
// prohibited", which every runtime reports at once as errno 113 (No route to
// host). Without the rules the same attempts time out or are refused, so the
// check needs no internet: 192.0.2.1 (TEST-NET-1) is never routed anywhere.
type egressProbe struct {
	name    string
	target  string // host:port; "gateway" is replaced with the bridge's address
	blocked bool   // whether the firewall must reject it
}

var egressProbes = []egressProbe{
	{"this host", "gateway:9", true},
	{"the cloud metadata address", "169.254.169.254:80", true},
	{"a private network", "10.255.255.1:443", true},
	{"an email port", "192.0.2.1:25", true},
	{"a web port", "192.0.2.1:443", false},
}

// probeScript prints "<index> <errno or ok or timeout>" for each target.
const probeScript = `import socket, sys
for i, target in enumerate(sys.argv[1:]):
    host, port = target.rsplit(":", 1)
    try:
        socket.create_connection((host, int(port)), 2).close(); result = "ok"
    except socket.timeout:
        result = "timeout"
    except OSError as e:
        result = str(e.errno)
    print(i, result, flush=True)
`

// CheckEgress runs a throwaway container on the app network, under the same
// runtime and restrictions as an app, and fails unless the firewall rejects
// every forbidden probe and lets the web port through. Sprout calls it at
// startup in web-only mode, so a host whose rules were lost (a reinstall, a
// flushed firewall, a renamed bridge) stops the API instead of running apps
// that could send spam or reach the provider's metadata service.
func (d *Docker) CheckEgress(ctx context.Context) error {
	if d.egress != EgressWebOnly {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ensureNetwork(ctx); err != nil {
		return errors.Join(ErrUnavailable, err)
	}
	var gateway bytes.Buffer
	if err := docker(ctx, nil, &gateway, "network", "inspect", networkName, "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}"); err != nil {
		return errors.Join(ErrUnavailable, err)
	}
	fields := strings.Fields(gateway.String())
	if len(fields) == 0 {
		return fmt.Errorf("%w: the app network has no gateway", ErrEgress)
	}
	args := append([]string{"run"}, sandbox.Args(d.sandbox)...)
	args = append(args, "--rm", "--pull=never", "--log-driver=none", "--label", labelPurpose+"=egress-check",
		"--network", networkName, "--user", nonRoot, "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--cpus", "0.5", "--memory", "128m", "--memory-swap", "128m", "--pids-limit", sandbox.Pids(d.sandbox, 16),
		"--mount", "type=bind,src="+ResolvConf+",dst=/etc/resolv.conf,readonly",
		d.python, "python", "-c", probeScript)
	for _, p := range egressProbes {
		args = append(args, strings.Replace(p.target, "gateway", fields[0], 1))
	}
	var out bytes.Buffer
	if err := docker(ctx, nil, &out, args...); err != nil {
		// Most often the resolver file is missing: sprout-egress never ran.
		return fmt.Errorf("%w: the check container could not run (is %s present?)", ErrEgress, ResolvConf)
	}
	return judge(out.String())
}

// judge reads the probe output and names the first rule that is not in force.
func judge(output string) error {
	results := map[int]string{}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		var index int
		var result string
		if _, err := fmt.Sscanf(line, "%d %s", &index, &result); err == nil {
			results[index] = result
		}
	}
	for i, p := range egressProbes {
		result, ok := results[i]
		if !ok {
			return fmt.Errorf("%w: no result for %s", ErrEgress, p.name)
		}
		if rejected := result == "113"; rejected != p.blocked {
			if p.blocked {
				return fmt.Errorf("%w: apps can reach %s (%s)", ErrEgress, p.name, result)
			}
			return fmt.Errorf("%w: the firewall also blocks %s", ErrEgress, p.name)
		}
	}
	return nil
}
