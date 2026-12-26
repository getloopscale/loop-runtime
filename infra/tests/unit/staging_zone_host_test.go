// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	zonePeerKey    = "xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg="
	zoneClientKey  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGq5sOtVu0tTeoJE9RKbmJnVQa8q0B5b0Fh7VvYgk8m3 loop-runtime-staging provisioner"
	zoneHostKey    = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBQ7e6gCw0n3cJ9Fv7jDKu2XoWfR0v6l3RcaH1pY2f0q"
	vpcNetworkID   = "0123456789abcdef0123456789abcdef"
	vpcNetworkName = "aws-emulator-vpc-1-10.40.0.0-16"
)

// zoneHostCommands: the host's tools, recorded in $STUB/calls. Docker has the VPC's network
// with the MTU option in $STUB/mtu (absent: no option), and one other network.
var zoneHostCommands = map[string]string{
	"systemctl": `echo "systemctl $*" >>"$STUB/calls"; [[ $1 != is-active ]]`,
	"ufw":       `echo "ufw $*" >>"$STUB/calls"`,
	"wg":        `case "$1" in genkey) echo private-key ;; pubkey) echo public-key ;; *) exit 2 ;; esac`,
	"ip": `echo "ip $*" >>"$STUB/calls"
[[ "$*" == "link show vx-vpc" ]] && exit 1
exit 0`,
	"docker": `echo "docker $*" >>"$STUB/calls"
case "$*" in
  "network ls"*) printf 'bridge\n` + vpcNetworkName + `\n' ;;
  "network inspect bridge"*Subnet*) echo "172.17.0.0/16 " ;;
  "network inspect ` + vpcNetworkName + `"*Subnet*) echo "10.40.0.0/16 " ;;
  *"{{.Id}}"*) echo ` + vpcNetworkID + ` ;;
  *bridge.name*) echo "<no value>" ;;
  *driver.mtu*) if [[ -f $STUB/mtu ]]; then cat "$STUB/mtu"; else echo "<no value>"; fi ;;
  *) echo "unexpected docker $*" >&2; exit 99 ;;
esac`,
	"install":  `[[ $1 == -d ]] && { shift; while [[ $1 == -* ]]; do shift 2; done; mkdir -p "$@"; exit 0; }; exit 2`,
	"id":       `exit 1`,
	"useradd":  `echo "useradd $*" >>"$STUB/calls"`,
	"usermod":  `echo "usermod $*" >>"$STUB/calls"`,
	"chmod":    `exit 0`,
	"apt-get":  `exit 0`,
	"iptables": `exit 0`,
}

func runZoneHost(t *testing.T, mtu string, args ...string) (clusterStub, string, string, error) {
	t.Helper()
	state := map[string]string{}
	if mtu != "" {
		state["mtu"] = mtu
	}
	s := newClusterStub(t, zoneHostCommands, state)
	root := t.TempDir()
	out, err := s.runArgs("zone-host/zone-host.sh", args, "HOST_ROOT="+root)
	return s, root, out, err
}

// runArgs runs a staging script with arguments, as run does without them.
func (s clusterStub) runArgs(script string, args []string, env ...string) (string, error) {
	s.t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join("infra", "staging", script)}, args...)...)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(s.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+s.dir)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func stagingVar(t *testing.T, name string) string {
	t.Helper()
	value, ok := stagingTaskfileVars(t)[name]
	if !ok {
		t.Fatalf("taskfiles/staging.yml has no var %s", name)
	}
	return fmt.Sprint(value)
}

func TestTheStagingEndOfTheZoneLinkTakesTheTunnelFromTheZoneHostOnly(t *testing.T) {
	cidr, mtu := stagingVar(t, "VPC_CIDR"), stagingVar(t, "VPC_NETWORK_MTU")
	s, root, out, err := runZoneHost(t, "", "link", "staging", zonePeerKey, stagingVar(t, "ZONE_HOST_PUBLIC_IP"), cidr, mtu)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	conf := readFile(t, filepath.Join(root, "etc/wireguard/wg-hosts.conf"))
	for _, want := range []string{
		"Address = 10.78.0.1/30", "ListenPort = 51821", "MTU = 1420",
		"PublicKey = " + zonePeerKey, "Endpoint = " + stagingVar(t, "ZONE_HOST_PUBLIC_IP") + ":51821", "AllowedIPs = 10.78.0.2/32",
		// The sandboxes' rootless Docker runs as another user and stays out of the tunnel.
		"iptables -I OUTPUT -o %i -m owner ! --uid-owner 0 -j REJECT",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("wg-hosts.conf lacks %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "private-key") && !strings.Contains(conf, "wg set %i private-key") {
		t.Errorf("the private key is in the configuration:\n%s", conf)
	}
	calls := s.calls()
	for _, want := range []string{
		"ufw allow proto udp from " + stagingVar(t, "ZONE_HOST_PUBLIC_IP") + " to any port 51821",
		"ufw allow in on wg-hosts proto udp from 10.78.0.2 to 10.78.0.1 port 4789",
		"systemctl restart wg-quick@wg-hosts",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("link did not run %q:\n%s", want, calls)
		}
	}
	linkState := readFile(t, filepath.Join(root, "etc/loop-runtime-staging/zone-link.env"))
	if !strings.Contains(linkState, "VPC_NETWORK_MTU="+mtu+"\n") || !strings.Contains(linkState, "VPC_CIDR="+cidr+"\n") {
		t.Errorf("zone-link.env is %q", linkState)
	}
}

func TestTheZoneLinkRefusesAnMTUTheTunnelCannotCarry(t *testing.T) {
	_, root, out, err := runZoneHost(t, "", "link", "zone", zonePeerKey, "189.24.5.17", "10.40.0.0/16", "1400")
	if err == nil {
		t.Fatalf("an MTU of 1400 over a 1420 tunnel was accepted:\n%s", out)
	}
	if _, statErr := os.Stat(filepath.Join(root, "etc/wireguard/wg-hosts.conf")); statErr == nil {
		t.Error("the tunnel was configured anyway")
	}
}

func TestTheVXLANJoinsTheVPCBridgeOnlyWhenTheNetworkHasTheMTU(t *testing.T) {
	mtu := stagingVar(t, "VPC_NETWORK_MTU")
	link := []string{"link", "zone", zonePeerKey, "189.24.5.17", stagingVar(t, "VPC_CIDR"), mtu}
	for _, c := range []struct {
		name, networkMTU string
		attaches         bool
	}{
		{"the network has the MTU", mtu, true},
		{"the network has Docker's default", "", false},
		{"the network has another MTU", "1500", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			state := map[string]string{}
			if c.networkMTU != "" {
				state["mtu"] = c.networkMTU
			}
			s := newClusterStub(t, zoneHostCommands, state)
			root := "HOST_ROOT=" + t.TempDir()
			if out, err := s.runArgs("zone-host/zone-host.sh", link, root); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			out, err := s.runArgs("zone-host/zone-host.sh", []string{"attach"}, root)
			calls := s.calls()
			attached := strings.Contains(calls, "ip link set vx-vpc master br-"+vpcNetworkID[:12])
			if attached != c.attaches || (err == nil) != c.attaches {
				t.Fatalf("attached %v, err %v:\n%s\n%s", attached, err, out, calls)
			}
			if !c.attaches {
				if !strings.Contains(out, "MTU") {
					t.Errorf("the refusal does not name the MTU: %s", out)
				}
				return
			}
			for _, want := range []string{
				"ip link add vx-vpc type vxlan id 4240 local 10.78.0.2 remote 10.78.0.1 dstport 4789 dev wg-hosts",
				"ip link set vx-vpc mtu " + mtu,
			} {
				if !strings.Contains(calls, want) {
					t.Errorf("attach did not run %q:\n%s", want, calls)
				}
			}
		})
	}
}

func TestTheZoneHostsEngineTakesTheProvisionersKeyForDialStdioOnly(t *testing.T) {
	s, root, out, err := runZoneHost(t, "", "docker-access", zoneClientKey)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	keys := readFile(t, filepath.Join(root, "var/lib/loopscale-zone/.ssh/authorized_keys"))
	want := `restrict,from="10.78.0.1",command="docker system dial-stdio" ` + zoneClientKey + "\n"
	if keys != want {
		t.Errorf("authorized_keys is\n%s\nnot\n%s", keys, want)
	}
	if !strings.Contains(s.calls(), "usermod --password * --append --groups docker loopscale-zone") {
		t.Errorf("the account was not given the docker group without a password:\n%s", s.calls())
	}
	if _, _, _, err := runZoneHost(t, "", "docker-access", "ssh-rsa AAAAB3NzaC1yc2E"); err == nil {
		t.Error("an RSA key was accepted")
	}
}

func TestTheProvisionerGetsTheZoneHostsEngineFromTheTaskfile(t *testing.T) {
	zone, gateway, ipRange := stagingVar(t, "ZONE_HOST_ZONE"), stagingVar(t, "ZONE_GATEWAY"), stagingVar(t, "ZONE_IP_RANGE")
	s := newClusterStub(t, zoneHostCommands, map[string]string{})
	root := t.TempDir()
	keyFile := filepath.Join(root, "etc/loop-runtime-staging/zone-host-docker-key")
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := s.runArgs("zone-host/zone-host.sh", []string{"engine-client", zone, zoneHostKey, gateway, ipRange}, "HOST_ROOT="+root); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var file struct {
		Zones map[string]struct {
			DockerHost string `json:"docker_host"`
			Gateway    string `json:"gateway"`
			IPRange    string `json:"ip_range"`
		} `json:"zones"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(root, "etc/loop-runtime-staging/zone-docker-hosts.json"))), &file); err != nil {
		t.Fatal(err)
	}
	got, ok := file.Zones[zone]
	if !ok || len(file.Zones) != 1 || got.DockerHost != "ssh://loopscale-zone@10.78.0.2" || got.Gateway != gateway || got.IPRange != ipRange {
		t.Errorf("zone-docker-hosts.json is %+v", file)
	}
	config := readFile(t, filepath.Join(root, "etc/ssh/ssh_config.d/60-loop-runtime-zone-hosts.conf"))
	for _, want := range []string{"Host 10.78.0.2", "User loopscale-zone", "StrictHostKeyChecking yes", "IdentitiesOnly yes", "ServerAliveInterval 10"} {
		if !strings.Contains(config, want) {
			t.Errorf("the ssh configuration lacks %q:\n%s", want, config)
		}
	}
	if known := readFile(t, filepath.Join(root, "etc/loop-runtime-staging/zone-hosts.known_hosts")); known != "10.78.0.2 "+zoneHostKey+"\n" {
		t.Errorf("known_hosts is %q", known)
	}
}

func TestTheZoneLinkUnitRunsTheScriptInstallShipsAndWatches(t *testing.T) {
	unit := readFile(t, filepath.Join(repoRoot(), "infra/staging/systemd/loop-runtime-zone-link.service"))
	install := readFile(t, filepath.Join(repoRoot(), "infra/staging/zone-host/install.sh"))
	if !strings.Contains(unit, "ExecStart=/usr/local/lib/loop-runtime-staging/zone-host.sh watch") || !strings.Contains(install, "LIB=/usr/local/lib/loop-runtime-staging") {
		t.Errorf("the unit does not run the zone-host.sh that install.sh installs:\n%s", unit)
	}
	if !strings.Contains(unit, "Restart=always") {
		t.Errorf("the watch is not started again when Docker's event stream ends:\n%s", unit)
	}
}
