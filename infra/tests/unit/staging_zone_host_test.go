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
// with the MTU option in $STUB/mtu (absent: no option), and one other network. vx-vpc is on
// the bridge in $STUB/vxmaster (absent: vx-vpc does not exist, and ip fails as it does).
var zoneHostCommands = map[string]string{
	"systemctl": `echo "systemctl $*" >>"$STUB/calls"; [[ $1 != is-active || -f $STUB/active ]]`,
	"ufw":       `echo "ufw $*" >>"$STUB/calls"`,
	"wg":        `case "$1" in genkey) echo PRIVATE-KEY-OF-THE-TEST ;; pubkey) echo xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg= ;; *) exit 2 ;; esac`,
	"ip": `echo "ip $*" >>"$STUB/calls"
[[ "$*" == "link show vx-vpc" ]] && exit 1
if [[ "$*" == "-o link show dev vx-vpc" ]]; then
  [[ -f $STUB/vxmaster ]] || { echo 'Device "vx-vpc" does not exist.' >&2; exit 1; }
  echo "4: vx-vpc: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1370 qdisc noqueue master $(cat "$STUB/vxmaster") state UNKNOWN"
fi
exit 0`,
	"docker": `echo "docker $*" >>"$STUB/calls"
case "$*" in
  "network ls"*) printf 'bridge\n` + vpcNetworkName + `\n' ;;
  "network inspect bridge"*Subnet*) echo "172.17.0.0/16 " ;;
  "network inspect ` + vpcNetworkName + `"*Subnet*) echo "10.40.0.0/16 " ;;
  *"{{.Id}}"*) echo ` + vpcNetworkID + ` ;;
  *bridge.name*) echo "<no value>" ;;
  *driver.mtu*) if [[ -f $STUB/mtu ]]; then cat "$STUB/mtu"; else echo "<no value>"; fi ;;
  "events "*) echo created-network-id ;;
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
		// The sandboxes' rootless Docker runs as another user and stays out of the tunnel; the
		// kernel's own packets, which have no owner, still go.
		"iptables -I OUTPUT -o %i -m owner --uid-owner 1-4294967294 -j REJECT",
		// The VXLAN listens on every address: only the tunnel may reach it.
		"iptables -I INPUT -p udp --dport 4789 ! -i %i -j DROP",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("wg-hosts.conf lacks %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "PRIVATE-KEY-OF-THE-TEST") || strings.Contains(out, "PRIVATE-KEY-OF-THE-TEST") {
		t.Errorf("the private key is in the configuration or the output:\n%s\n%s", conf, out)
	}
	calls := s.calls()
	for _, want := range []string{
		"ufw allow proto udp from " + stagingVar(t, "ZONE_HOST_PUBLIC_IP") + " to any port 51821",
		"ufw allow in on wg-hosts proto udp from 10.78.0.2 to 10.78.0.1 port 4789",
		"systemctl start wg-quick@wg-hosts",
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
	// install.sh puts the script there: TestTheZoneHostInstallGivesTheProvisionerTheZoneHostsEngine.
	if !strings.Contains(unit, "ExecStart=/usr/local/lib/loop-runtime-staging/zone-host.sh watch") {
		t.Errorf("the unit does not run the zone-host.sh that install.sh installs:\n%s", unit)
	}
	if !strings.Contains(unit, "Restart=always") {
		t.Errorf("the watch is not started again when Docker's event stream ends:\n%s", unit)
	}
}

func TestTheZoneLinkLeavesAnUnchangedRunningTunnelAlone(t *testing.T) {
	s := newClusterStub(t, zoneHostCommands, map[string]string{})
	root := "HOST_ROOT=" + t.TempDir()
	link := []string{"link", "zone", zonePeerKey, "189.24.5.17", "10.40.0.0/16", "1370"}
	if out, err := s.runArgs("zone-host/zone-host.sh", link, root); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(s.calls(), "ufw prepend allow in on wg-hosts proto tcp from 10.78.0.1 to 10.78.0.2 port 22") {
		t.Errorf("the zone end does not take the provisioner's ssh over the tunnel first:\n%s", s.calls())
	}
	if err := os.WriteFile(filepath.Join(s.dir, "active"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "calls"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := s.runArgs("zone-host/zone-host.sh", link, root); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(s.calls(), "systemctl start") || strings.Contains(s.calls(), "systemctl stop") {
		t.Errorf("an unchanged running tunnel was restarted:\n%s", s.calls())
	}
}

// zoneInstallCommands: both hosts as the tools of this machine. ssh runs its command here,
// as the remote shell would parse it, so the quoting install.sh sends is what is tested.
var zoneInstallCommands = map[string]string{
	"ssh": `while [[ $1 == -o ]]; do shift 2; done
echo "ssh $1" >>"$STUB/calls"
shift
exec bash -c "$*"`,
	"dpkg-query": `echo "$STUB_DOCKER_VERSION"`,
	"apt-mark":   `[[ $1 == showhold ]] || echo "apt-mark $*" >>"$STUB/calls"`,
	"curl":       `while [[ $# -gt 0 ]]; do [[ $1 == -o ]] && { echo key >"$2"; exit 0; }; shift; done; exit 2`,
	"gpg":        `echo "pub:-:4096:1:8D81803C0EBFCD88:"; echo "fpr:::::::::9DC858229FC7DD38854AE2D88D81803C0EBFCD88:"`,
	"docker":     `echo "docker $*" >>"$STUB/calls"; [[ "$*" == *version* ]] && echo 29.10.0; exit 0`,
	"sysctl":     `exit 0`,
	"ping":       `echo "ping $*" >>"$STUB/calls"`,
	"ssh-keygen": `while [[ $1 != -f ]]; do shift; done; echo private >"$2"; echo "` + zoneClientKey + `" >"$2.pub"`,
}

func runZoneInstall(t *testing.T, dockerVersion string) (clusterStub, string, string, error) {
	t.Helper()
	commands := map[string]string{}
	for name, body := range zoneHostCommands {
		commands[name] = body
	}
	for name, body := range zoneInstallCommands {
		commands[name] = body
	}
	s := newClusterStub(t, commands, map[string]string{})
	root := t.TempDir()
	for path, content := range map[string]string{
		"etc/os-release":                   "VERSION_CODENAME=noble\n",
		"etc/ssh/ssh_host_ed25519_key.pub": zoneHostKey + " root@zone-host\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"etc/sysctl.d", "etc/systemd/system"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"HOST_ROOT=" + root, "STUB_DOCKER_VERSION=" + stagingVar(t, "DOCKER_CE_VERSION"),
		"STAGING_SSH=staging", "STAGING_PUBLIC_IP=" + stagingVar(t, "STAGING_PUBLIC_IP"),
		"ZONE_HOST_SSH=zone", "ZONE_HOST_PUBLIC_IP=" + stagingVar(t, "ZONE_HOST_PUBLIC_IP"),
		"ZONE=" + stagingVar(t, "ZONE_HOST_ZONE"), "ZONE_GATEWAY=" + stagingVar(t, "ZONE_GATEWAY"),
		"ZONE_IP_RANGE=" + stagingVar(t, "ZONE_IP_RANGE"), "VPC_CIDR=" + stagingVar(t, "VPC_CIDR"),
		"VPC_NETWORK_MTU=" + stagingVar(t, "VPC_NETWORK_MTU"),
		"DOCKER_CE_VERSION=" + dockerVersion, "CONTAINERD_VERSION=" + stagingVar(t, "CONTAINERD_VERSION")}
	out, err := s.runArgs("zone-host/install.sh", nil, env...)
	return s, root, out, err
}

func TestTheZoneHostInstallGivesTheProvisionerTheZoneHostsEngine(t *testing.T) {
	s, root, out, err := runZoneInstall(t, stagingVar(t, "DOCKER_CE_VERSION"))
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, s.calls())
	}
	// The key and the host key went through ssh whole: each is one argument there.
	keys := readFile(t, filepath.Join(root, "var/lib/loopscale-zone/.ssh/authorized_keys"))
	if !strings.HasSuffix(keys, " "+zoneClientKey+"\n") {
		t.Errorf("authorized_keys is %q", keys)
	}
	if known := readFile(t, filepath.Join(root, "etc/loop-runtime-staging/zone-hosts.known_hosts")); known != "10.78.0.2 "+zoneHostKey+"\n" {
		t.Errorf("known_hosts is %q", known)
	}
	if !strings.Contains(readFile(t, filepath.Join(root, "etc/loop-runtime-staging/zone-docker-hosts.json")), stagingVar(t, "ZONE_GATEWAY")) {
		t.Error("the provisioner's zone file was not written")
	}
	for _, path := range []string{"usr/local/lib/loop-runtime-staging/zone-host.sh", "etc/systemd/system/loop-runtime-zone-link.service", "etc/sysctl.d/90-loop-runtime-staging.conf"} {
		if _, err := os.Stat(filepath.Join(root, path)); err != nil {
			t.Errorf("%s was not installed: %v", path, err)
		}
	}
	calls := s.calls()
	for _, want := range []string{"ssh staging", "ssh zone", "ping -c 3 -W 2 -q 10.78.0.2", "docker --host ssh://loopscale-zone@10.78.0.2 version"} {
		if !strings.Contains(calls, want) {
			t.Errorf("install.sh did not run %q:\n%s", want, calls)
		}
	}
}

func TestTheZoneHostInstallStopsWhenTheStagingHostRunsAnotherDocker(t *testing.T) {
	s, _, out, err := runZoneInstall(t, "5:28.0.0-1~ubuntu.24.04~noble")
	if err == nil || !strings.Contains(out, "runs docker-ce") {
		t.Fatalf("got %v:\n%s", err, out)
	}
	if strings.Contains(s.calls(), "ssh zone") {
		t.Errorf("the zone host was touched:\n%s", s.calls())
	}
}

func TestTheWatchAttachesAgainOnANewNetworkAndOutlivesARefusal(t *testing.T) {
	s := newClusterStub(t, zoneHostCommands, map[string]string{})
	root := "HOST_ROOT=" + t.TempDir()
	link := []string{"link", "zone", zonePeerKey, "189.24.5.17", "10.40.0.0/16", "1370"}
	if out, err := s.runArgs("zone-host/zone-host.sh", link, root); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// The network has Docker's default MTU: both attaches are refused, and the watch goes on
	// to the end of the event stream.
	out, err := s.runArgs("zone-host/zone-host.sh", []string{"watch"}, root)
	if err != nil {
		t.Fatalf("the watch stopped on a refusal: %v\n%s", err, out)
	}
	if got := strings.Count(out, "was not attached"); got != 2 {
		t.Errorf("%d attaches were reported refused, not the first one and the new network's:\n%s", got, out)
	}
	if !strings.Contains(s.calls(), "docker events --since ") {
		t.Errorf("the event stream does not start before the first attach:\n%s", s.calls())
	}
}

// The metrics store is reached through wg-metrics, which ends on the staging host only. A
// node on the zone host has the zone host's bridge as its gateway, which would send the
// store's traffic to the internet, so the zone host hands it to the VPC's gateway on the
// staging host over the VPC's own network. The staging host routes it into the tunnel itself
// and adds no such route.
func TestTheZoneHostSendsTheMetricsStoresTrafficToTheStagingHost(t *testing.T) {
	mtu := stagingVar(t, "VPC_NETWORK_MTU")
	route := "ip route replace 10.77.0.1/32 via 10.40.0.1 dev br-" + vpcNetworkID[:12]
	for role, routed := range map[string]bool{"zone": true, "staging": false} {
		t.Run(role, func(t *testing.T) {
			s := newClusterStub(t, zoneHostCommands, map[string]string{"mtu": mtu})
			root := "HOST_ROOT=" + t.TempDir()
			link := []string{"link", role, zonePeerKey, "189.24.5.17", stagingVar(t, "VPC_CIDR"), mtu}
			if out, err := s.runArgs("zone-host/zone-host.sh", link, root); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if out, err := s.runArgs("zone-host/zone-host.sh", []string{"attach"}, root); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := strings.Contains(s.calls(), route); got != routed {
				t.Fatalf("%s host: route to the metrics store through the staging host = %v, want %v:\n%s", role, got, routed, s.calls())
			}
		})
	}
}

// The zone host routes the address the metrics store's tunnel gives the store.
func TestTheZoneHostRoutesTheMetricsStoresTunnelAddress(t *testing.T) {
	assignment := func(script, name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "staging", script))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, name+"="); ok {
				return v
			}
		}
		t.Fatalf("%s assigns no %s", script, name)
		return ""
	}
	if zone, store := assignment("zone-host/zone-host.sh", "METRICS_STORE_ADDRESS"), assignment("metrics-store/wireguard.sh", "STORE_ADDRESS"); zone != store {
		t.Errorf("the zone host routes %s, but the metrics store is %s in wg-metrics", zone, store)
	}
}
