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

// The provisioner runs the zone host's zone on its engine, from the file
// `task staging:zone-host` writes, and creates every VPC network with the MTU the tunnel
// carries. Without the flags the zone host is installed and never used; with another MTU
// the VXLAN keeper refuses the bridge and the zone's nodes never reach the control planes.
func TestTheProvisionerUnitRunsTheZoneHostsZoneWithTheVPCMTU(t *testing.T) {
	unit := readFile(t, filepath.Join(repoRoot(), "infra/staging/systemd/aws-emulator-eks.service"))
	script := readFile(t, filepath.Join(repoRoot(), "infra/staging/zone-host/zone-host.sh"))
	zoneFile := regexp.MustCompile(`(?m)^ZONE_FILE="\$ROOT(/[^"]+)"$`).FindStringSubmatch(script)
	if zoneFile == nil {
		t.Fatal("zone-host.sh no longer names ZONE_FILE")
	}
	exec := regexp.MustCompile(`(?m)^ExecStart=(.*)$`).FindStringSubmatch(unit)
	if exec == nil {
		t.Fatalf("aws-emulator-eks.service has no ExecStart:\n%s", unit)
	}
	args := strings.Fields(exec[1])
	flag := func(name string) string {
		for i, arg := range args {
			if arg == name && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	if got := flag("--zone-docker-hosts"); got != zoneFile[1] {
		t.Errorf("the provisioner reads --zone-docker-hosts %q, want %q, the file install.sh writes", got, zoneFile[1])
	}
	if got, want := flag("--vpc-network-mtu"), stagingVar(t, "VPC_NETWORK_MTU"); got != want {
		t.Errorf("the provisioner creates VPC networks with --vpc-network-mtu %q, want VPC_NETWORK_MTU %q", got, want)
	}
}

// A rebuild whose VPC network came up without the MTU, or without the VXLAN to the zone
// host on its bridge, leaves the zone's nodes cut off. It fails right after the
// infrastructure, before the platform is installed on a cluster that lacks a node.
func TestTheRebuildChecksTheVPCNetworkBeforeThePlatform(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Tasks map[string]struct {
			Cmds []any `yaml:"cmds"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, cmd := range file.Tasks["up"].Cmds {
		if m, ok := cmd.(map[string]any); ok {
			order = append(order, m["task"].(string))
		}
	}
	at := func(name string) int {
		for i, n := range order {
			if n == name {
				return i
			}
		}
		return -1
	}
	check, infra, platform := at("vpc-network-check"), at("infrastructure"), at("platform")
	if check < 0 || check != infra+1 || check > platform {
		t.Fatalf("task up runs %v; want vpc-network-check right after infrastructure, before platform", order)
	}
	check2 := file.Tasks["vpc-network-check"].Cmds
	if len(check2) == 0 {
		t.Fatal("task vpc-network-check has no cmds")
	}
	want := "infra/staging/zone-host/zone-host.sh verify {{.VPC_CIDR}} {{.VPC_NETWORK_MTU}}"
	if line, _ := check2[0].(string); !strings.Contains(line, want) {
		t.Errorf("task vpc-network-check runs %v, want it to run %q", check2, want)
	}
}

func TestVerifyPassesOnlyWithTheMTUAndTheVXLANOnTheVPCBridge(t *testing.T) {
	cidr, mtu := stagingVar(t, "VPC_CIDR"), stagingVar(t, "VPC_NETWORK_MTU")
	bridge := "br-" + vpcNetworkID[:12]
	for _, c := range []struct {
		name                 string
		networkMTU, vxMaster string
		zoneFile, passes     bool
		mentions             string
	}{
		{"the network has the MTU and the VXLAN is on its bridge", mtu, bridge, true, true, ""},
		{"the network has Docker's default MTU", "", bridge, true, false, "MTU"},
		{"the network has another MTU", "1500", bridge, true, false, "MTU"},
		{"the VXLAN is on no bridge", mtu, "", true, false, "vx-vpc"},
		{"the VXLAN is on an old bridge", mtu, "br-000000000000", true, false, "vx-vpc"},
		{"the zone host was never installed", mtu, bridge, false, false, "task staging:zone-host"},
	} {
		t.Run(c.name, func(t *testing.T) {
			state := map[string]string{}
			if c.networkMTU != "" {
				state["mtu"] = c.networkMTU
			}
			if c.vxMaster != "" {
				state["vxmaster"] = c.vxMaster
			}
			s := newClusterStub(t, zoneHostCommands, state)
			root := t.TempDir()
			if c.zoneFile {
				path := filepath.Join(root, "etc/loop-runtime-staging/zone-docker-hosts.json")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(`{"zones":{}}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := s.runArgs("zone-host/zone-host.sh", []string{"verify", cidr, mtu}, "HOST_ROOT="+root, "ZONE_VERIFY_SECONDS=0")
			if (err == nil) != c.passes {
				t.Fatalf("verify passed %v, want %v:\n%s", err == nil, c.passes, out)
			}
			if c.mentions != "" && !strings.Contains(out, c.mentions) {
				t.Errorf("the refusal does not name %q: %s", c.mentions, out)
			}
		})
	}
}

func TestVerifyFailsWhenNoNetworkHasTheVPCsCIDR(t *testing.T) {
	s := newClusterStub(t, zoneHostCommands, map[string]string{"mtu": "1370", "vxmaster": "br-" + vpcNetworkID[:12]})
	root := t.TempDir()
	path := filepath.Join(root, "etc/loop-runtime-staging/zone-docker-hosts.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"zones":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := s.runArgs("zone-host/zone-host.sh", []string{"verify", "10.99.0.0/16", "1370"}, "HOST_ROOT="+root, "ZONE_VERIFY_SECONDS=0")
	if err == nil || !strings.Contains(out, "10.99.0.0/16") {
		t.Fatalf("verify passed or did not name the CIDR without a network of it (err %v):\n%s", err, out)
	}
}
