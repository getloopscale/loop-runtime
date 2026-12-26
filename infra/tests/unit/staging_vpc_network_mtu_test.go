// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestTheRebuildFailsWhenTheVPCNetworkComesUpWithoutTheMTU(t *testing.T) {
	mtu := stagingVar(t, "VPC_NETWORK_MTU")
	for _, c := range []struct {
		name, networkMTU string
		passes           bool
	}{
		{"with the MTU", mtu, true},
		{"with Docker's default", "", false},
		{"with another MTU", "1500", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			state := map[string]string{}
			if c.networkMTU != "" {
				state["mtu"] = c.networkMTU
			}
			s := newClusterStub(t, zoneHostCommands, state)
			out, err := s.runArgs("zone-host/zone-host.sh", []string{"vpc-network-check", stagingVar(t, "VPC_CIDR"), mtu}, "HOST_ROOT="+t.TempDir())
			if (err == nil) != c.passes {
				t.Fatalf("passed %v:\n%s", err == nil, out)
			}
			if !c.passes && !strings.Contains(out, "VPC_NETWORK_MTU") {
				t.Errorf("the failure does not name VPC_NETWORK_MTU: %s", out)
			}
		})
	}
}

// stagingTask is the shell of every command of a task of taskfiles/staging.yml, in order.
func stagingTask(t *testing.T, name string) string {
	t.Helper()
	var file struct {
		Tasks map[string]struct {
			Cmds []any `yaml:"cmds"`
		} `yaml:"tasks"`
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	task, ok := file.Tasks[name]
	if !ok {
		t.Fatalf("taskfiles/staging.yml has no task %s", name)
	}
	var cmds []string
	for _, cmd := range task.Cmds {
		if line, ok := cmd.(string); ok {
			cmds = append(cmds, line)
		}
	}
	return strings.Join(cmds, "\n")
}

func TestTheRebuildChecksTheVPCNetworkAfterTheInfrastructureAndClearsTheZoneHostsFirst(t *testing.T) {
	infrastructure := stagingTask(t, "infrastructure")
	apply, check := strings.Index(infrastructure, "terragrunt run --all"), strings.Index(infrastructure, "zone-host.sh vpc-network-check {{.VPC_CIDR}} {{.VPC_NETWORK_MTU}}")
	if apply < 0 || check < apply {
		t.Errorf("staging:infrastructure does not check the VPC network after the apply:\n%s", infrastructure)
	}
	down := stagingTask(t, "down")
	stop, clear := strings.Index(down, "systemctl stop aws-emulator-eks.service"), strings.Index(down, "zone-host.sh down")
	if stop < 0 || clear < stop {
		t.Errorf("staging:down does not clear the zone hosts after the provisioner stops:\n%s", down)
	}
}

func TestTheProvisionerCreatesTheVPCNetworkWithTheMTUOfTheTaskfile(t *testing.T) {
	unit := readFile(t, filepath.Join(repoRoot(), "infra/staging/systemd/aws-emulator-eks.service"))
	execStart := regexp.MustCompile(`(?m)^ExecStart=(.*)$`).FindStringSubmatch(unit)
	if execStart == nil {
		t.Fatalf("no ExecStart:\n%s", unit)
	}
	if !strings.Contains(execStart[1], " --vpc-network-mtu "+stagingVar(t, "VPC_NETWORK_MTU")+" ") {
		t.Errorf("the provisioner does not create VPC networks at VPC_NETWORK_MTU: %s", execStart[1])
	}
	if !strings.Contains(execStart[1], " --zone-docker-hosts ${ZONE_DOCKER_HOSTS}") || !strings.Contains(unit, "EnvironmentFile=-/etc/loop-runtime-staging/zone-docker-hosts.env") {
		t.Errorf("the provisioner does not read the zone hosts from the file engine-client names:\n%s", unit)
	}

	s := newClusterStub(t, zoneHostCommands, map[string]string{})
	root := t.TempDir()
	key := filepath.Join(root, "etc/loop-runtime-staging/zone-host-docker-key")
	if err := os.MkdirAll(filepath.Dir(key), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"engine-client", stagingVar(t, "ZONE_HOST_ZONE"), zoneHostKey, stagingVar(t, "ZONE_GATEWAY"), stagingVar(t, "ZONE_IP_RANGE")}
	if out, err := s.runArgs("zone-host/zone-host.sh", args, "HOST_ROOT="+root); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	env := readFile(t, filepath.Join(root, "etc/loop-runtime-staging/zone-docker-hosts.env"))
	if env != "ZONE_DOCKER_HOSTS=/etc/loop-runtime-staging/zone-docker-hosts.json\n" {
		t.Errorf("zone-docker-hosts.env is %q", env)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/loop-runtime-staging/zone-docker-hosts.json")); err != nil {
		t.Errorf("the file the env names was not written: %v", err)
	}
}

// zoneDownCommands: a zone host's engine with two node containers and a VPC network, or one
// that does not answer when $STUB/down exists.
var zoneDownCommands = map[string]string{
	"docker": `echo "docker $*" >>"$STUB/calls"
[[ $1 == --host ]] || { echo "the local engine was asked: $*" >&2; exit 98; }
[[ -f $STUB/down ]] && { echo "ssh: connect to host 10.78.0.2 port 22: Connection timed out" >&2; exit 255; }
case "$*" in
  *" ps -aq --filter label=aws-emulator.instance-id") printf 'c1\nc2\n' ;;
  *" network ls -q --filter label=aws-emulator.vpc-id") echo n1 ;;
  *" rm -f c1 c2"|*" network rm n1") ;;
  *) echo "unexpected docker $*" >&2; exit 99 ;;
esac`,
}

func runZoneDown(t *testing.T, zones string, down bool) (clusterStub, string, error) {
	t.Helper()
	state := map[string]string{}
	if down {
		state["down"] = ""
	}
	s := newClusterStub(t, zoneDownCommands, state)
	root := t.TempDir()
	if zones != "" {
		file := filepath.Join(root, "etc/loop-runtime-staging/zone-docker-hosts.json")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(zones), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := s.runArgs("zone-host/zone-host.sh", []string{"down"}, "HOST_ROOT="+root)
	return s, out, err
}

const stagingZones = `{"zones": {"us-east-1c": {"docker_host": "ssh://loopscale-zone@10.78.0.2", "gateway": "10.40.0.3", "ip_range": "10.40.255.192/27"}}}`

func TestStagingDownRemovesTheNodesAndNetworksOfEveryZoneHost(t *testing.T) {
	s, out, err := runZoneDown(t, stagingZones, false)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"docker --host ssh://loopscale-zone@10.78.0.2 rm -f c1 c2",
		"docker --host ssh://loopscale-zone@10.78.0.2 network rm n1",
	} {
		if !strings.Contains(s.calls(), want) {
			t.Errorf("down did not run %q:\n%s", want, s.calls())
		}
	}
}

func TestStagingDownFailsWhenAZoneHostDoesNotAnswer(t *testing.T) {
	_, out, err := runZoneDown(t, stagingZones, true)
	if err == nil || !strings.Contains(out, "did not answer") {
		t.Fatalf("got %v:\n%s", err, out)
	}
}

func TestStagingDownWithoutZoneHostsAsksNoEngine(t *testing.T) {
	s, out, err := runZoneDown(t, "", false)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if s.calls() != "" {
		t.Errorf("down asked an engine with no zone host:\n%s", s.calls())
	}
}
