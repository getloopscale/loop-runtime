// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// prodHostCommands: the tools of the machine prod-host.sh runs on, recorded in $STUB/calls.
// Docker has the networks named in $STUB/networks, each with the subnet in
// $STUB/subnet-<name>, and refuses anything but reading them. curl serves $STUB/k3s as the
// release's binary. ufw lists $STUB/ufw-status; findmnt lists $STUB/mounts; iptables-save
// prints $STUB/iptables and iptables-restore keeps what it is given in $STUB/iptables-restored.
var prodHostCommands = map[string]string{
	"docker": `echo "docker $*" >>"$STUB/calls"
case "$*" in
  "network ls --quiet") cat "$STUB/networks" 2>/dev/null || true ;;
  "network inspect --format "*) name="${*: -1}"; cat "$STUB/subnet-$name"; echo ;;
  *) echo "prod-host.sh may only read Docker, ran: docker $*" >&2; exit 99 ;;
esac`,
	"curl": `echo "curl $*" >>"$STUB/calls"
out=""; while (($#)); do [[ $1 == -o ]] && { out="$2"; shift; }; shift; done
cp "$STUB/k3s" "$out"`,
	"systemctl": `echo "systemctl $*" >>"$STUB/calls"; [[ $1 != is-active || -f $STUB/active ]]`,
	"ufw": `echo "ufw $*" >>"$STUB/calls"
[[ "$*" == "status numbered" ]] && cat "$STUB/ufw-status"
exit 0`,
	// k3s kubectl apply keeps what it is given in $STUB/applied.
	"k3s": `echo "k3s $*" >>"$STUB/calls"
[[ "$*" == "kubectl apply -f -" ]] && { cat >"$STUB/applied"; echo "secret/applied"; }
exit 0`,
	"findmnt":           `cat "$STUB/mounts" 2>/dev/null || true`,
	"umount":            `echo "umount $*" >>"$STUB/calls"`,
	"ip":                `echo "ip $*" >>"$STUB/calls"`,
	"kill":              `echo "kill $*" >>"$STUB/calls"`,
	"iptables-save":     `cat "$STUB/iptables"`,
	"iptables-restore":  `cat >"$STUB/iptables-restored"`,
	"ip6tables-save":    `cat "$STUB/iptables"`,
	"ip6tables-restore": `cat >"$STUB/ip6tables-restored"`,
}

type prodHost struct {
	stub clusterStub
	root string
}

func newProdHost(t *testing.T, state map[string]string) prodHost {
	t.Helper()
	if state == nil {
		state = map[string]string{}
	}
	if _, ok := state["networks"]; !ok {
		// The second staging host as it is: the staging VPC's network and docker0.
		state["networks"] = "aws-emulator-vpc-000000000000000cc-10.40.0.0-16\nbridge\n"
		state["subnet-aws-emulator-vpc-000000000000000cc-10.40.0.0-16"] = "10.40.0.0/16 "
		state["subnet-bridge"] = "172.17.0.0/16 "
	}
	if _, ok := state["k3s"]; !ok {
		state["k3s"] = "the k3s binary of the test"
	}
	return prodHost{stub: newClusterStub(t, prodHostCommands, state), root: t.TempDir()}
}

func (h prodHost) run(args ...string) (string, error) {
	h.stub.t.Helper()
	sum := sha256.Sum256([]byte(h.stub.file("k3s")))
	cmd := exec.Command("bash", append([]string{filepath.Join("infra", "prod-host", "prod-host.sh")}, args...)...)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+h.stub.dir,
		"HOST_ROOT="+h.root, "TEST_K3S_SHA256="+hex.EncodeToString(sum[:]))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h prodHost) path(p string) string { return filepath.Join(h.root, p) }

// dockerCallsOnlyRead fails when prod-host.sh ran a Docker command other than listing and
// inspecting networks: the engine is staging's.
func dockerCallsOnlyRead(t *testing.T, calls string) {
	t.Helper()
	for _, line := range strings.Split(calls, "\n") {
		if strings.HasPrefix(line, "docker ") &&
			!strings.HasPrefix(line, "docker network ls --quiet") && !strings.HasPrefix(line, "docker network inspect --format ") {
			t.Errorf("prod-host.sh changed the staging Docker engine: %s", line)
		}
	}
}

func TestProdHostRefusesAPodCIDRThatOverlapsADockerNetwork(t *testing.T) {
	h := newProdHost(t, map[string]string{
		"networks":           "screens-net\n",
		"subnet-screens-net": "10.88.4.0/24 ",
	})
	out, err := h.run("check-cidrs")
	if err == nil || !strings.Contains(out, "10.88.0.0/16 overlaps 10.88.4.0/24") {
		t.Fatalf("check-cidrs with a Docker network inside the pod CIDR: err = %v, want a refusal naming both:\n%s", err, out)
	}
}

func TestProdHostCIDRsStayOutOfEveryStagingRange(t *testing.T) {
	h := newProdHost(t, nil)
	out, err := h.run("check-cidrs")
	if err != nil {
		t.Fatalf("check-cidrs on the second staging host as it is: %v\n%s", err, out)
	}
	for _, staging := range []string{"10.40.0.0/16", "10.77.0.0/16", "10.78.0.0/16", "172.29.0.0/16", "172.17.0.0/16"} {
		if !strings.Contains(out, staging) {
			t.Errorf("check-cidrs did not check %s, a staging range:\n%s", staging, out)
		}
	}
}

func TestProdHostInstallRunsK3sWithItsOwnStateAndLeavesDockerAlone(t *testing.T) {
	h := newProdHost(t, nil)
	out, err := h.run("install")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	config := readFile(t, h.path("etc/rancher/k3s/config.yaml"))
	for _, want := range []string{
		"cluster-cidr: 10.88.0.0/16", "service-cidr: 10.89.0.0/16", "flannel-backend: host-gw",
		"data-dir: /var/lib/loopscale-prod/k3s", "root-dir=/var/lib/loopscale-prod/kubelet",
		"default-local-storage-path: /var/lib/loopscale-prod/storage", "secrets-encryption: true",
		"  - traefik", "  - servicelb",
	} {
		if !strings.Contains(config, want) {
			t.Errorf("k3s config.yaml lacks %q:\n%s", want, config)
		}
	}
	if got := readFile(t, h.path("usr/local/bin/k3s")); got != "the k3s binary of the test" {
		t.Errorf("installed k3s binary = %q, want the verified download", got)
	}
	unit := readFile(t, h.path("etc/systemd/system/loopscale-prod-k3s.service"))
	for _, want := range []string{"ExecStart=/usr/local/bin/k3s server", "CPUWeight=1000", "MemoryMin=6G", "KillMode=process"} {
		if !strings.Contains(unit, want) {
			t.Errorf("loopscale-prod-k3s.service lacks %q", want)
		}
	}
	info, err := os.Stat(h.path("etc/loopscale-prod/secrets"))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("/etc/loopscale-prod/secrets: %v, mode %v, want a directory with mode 700", err, info.Mode().Perm())
	}
	calls := h.stub.calls()
	if !strings.Contains(calls, "systemctl start loopscale-prod-k3s.service") {
		t.Errorf("install did not start the unit:\n%s", calls)
	}
	if !strings.Contains(calls, "curl -fsSL --retry 3 -o "+h.path("usr/local/bin/k3s.new")+" https://github.com/k3s-io/k3s/releases/download/v1.34.13%2Bk3s1/k3s") {
		t.Errorf("install did not download the pinned release:\n%s", calls)
	}
	dockerCallsOnlyRead(t, calls)
}

func TestProdHostInstallRefusesABinaryThatIsNotThePinnedRelease(t *testing.T) {
	h := newProdHost(t, nil)
	cmd := exec.Command("bash", filepath.Join("infra", "prod-host", "prod-host.sh"), "install")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+h.stub.dir,
		"HOST_ROOT="+h.root)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "want b9a7c47aab81db66d0253378ddea0d06f8a6dca4dace7a26db3f00fa2f0e3717") {
		t.Fatalf("install with a binary that is not the release: err = %v, want a refusal naming the pinned sha256:\n%s", err, out)
	}
	for _, p := range []string{"usr/local/bin/k3s", "usr/local/bin/k3s.new", "etc/systemd/system/loopscale-prod-k3s.service"} {
		if _, err := os.Stat(h.path(p)); err == nil {
			t.Errorf("%s exists after the refused download", p)
		}
	}
}

func TestProdHostFirewallOpensHTTPSToCloudflareOnly(t *testing.T) {
	h := newProdHost(t, map[string]string{"ufw-status": `Status: active

     To                         Action      From
     --                         ------      ----
[ 1] 443/tcp                    ALLOW IN    173.245.48.0/20            # loopscale-prod https from cloudflare
[ 2] 443/tcp                    ALLOW IN    179.236.93.116             # loopscale-prod https from the probe
`})
	out, err := h.run("firewall")
	if err != nil {
		t.Fatalf("firewall: %v\n%s", err, out)
	}
	ranges := 0
	for _, line := range strings.Split(readFile(t, filepath.Join(repoRoot(), "infra", "prod-host", "cloudflare-ips.txt")), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ranges++
		want := "ufw allow proto tcp from " + line + " to any port 443 comment loopscale-prod https from cloudflare"
		if !strings.Contains(h.stub.calls(), want) {
			t.Errorf("firewall did not run %q", want)
		}
	}
	allows := 0
	for _, line := range strings.Split(h.stub.calls(), "\n") {
		if strings.HasPrefix(line, "ufw allow") {
			allows++
			if !strings.Contains(line, " port 443 ") || !strings.Contains(line, "comment loopscale-prod") {
				t.Errorf("firewall opened more than HTTPS, or without its comment: %s", line)
			}
		}
	}
	if allows != ranges {
		t.Errorf("firewall ran %d ufw allow, want one per Cloudflare range, %d", allows, ranges)
	}
	// The probe goes through Cloudflare: the rule an earlier version opened to it goes, and
	// Cloudflare's stays.
	if !strings.Contains(h.stub.calls(), "ufw --force delete 2") {
		t.Errorf("firewall left the probe's rule open:\n%s", h.stub.calls())
	}
	if strings.Contains(h.stub.calls(), "ufw --force delete 1") {
		t.Errorf("firewall deleted a Cloudflare rule:\n%s", h.stub.calls())
	}
}

func TestProdHostUninstallRemovesOnlyWhatItInstalled(t *testing.T) {
	h := newProdHost(t, map[string]string{
		"active": "",
		"ufw-status": `Status: active

     To                         Action      From
     --                         ------      ----
[ 1] 10.78.0.2 22/tcp on wg-hosts ALLOW IN    10.78.0.1                  # zone host engine over the tunnel
[ 2] 51821/udp                  ALLOW IN    189.24.5.17                # zone host wireguard
[ 3] 443/tcp                    ALLOW IN    173.245.48.0/20            # loopscale-prod https from cloudflare
[ 4] 443/tcp                    ALLOW IN    179.236.93.116             # loopscale-prod https from the probe
`,
		"iptables": `*filter
:DOCKER-USER - [0:0]
:KUBE-FORWARD - [0:0]
-A FORWARD -j DOCKER-USER
-A FORWARD -m comment --comment "kubernetes forwarding rules" -j KUBE-FORWARD
-A INPUT ! -i wg-hosts -p udp -m udp --dport 4789 -j DROP
-A FLANNEL-FWD -s 10.88.0.0/16 -j ACCEPT
COMMIT
`,
	})
	if out, err := h.run("install"); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	// What is not production's and lives beside it: Docker's data and the owner's secrets.
	for _, p := range []string{"var/lib/docker/volumes/a-staging-node", "etc/loopscale-prod/secrets/ghcr-pull.json", "var/lib/loopscale-prod/storage/pvc-1/data"} {
		if err := os.MkdirAll(filepath.Dir(h.path(p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.path(p), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(h.stub.dir, "mounts"), []byte(h.path("run/k3s/containerd/shm")+"\n"+h.path("var/lib/docker/overlay2/x/merged")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Only what uninstall runs is recorded from here on.
	if err := os.WriteFile(filepath.Join(h.stub.dir, "calls"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := h.run("uninstall")
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	for _, gone := range []string{"var/lib/loopscale-prod", "etc/rancher/k3s", "usr/local/bin/k3s", "etc/systemd/system/loopscale-prod-k3s.service"} {
		if _, err := os.Stat(h.path(gone)); err == nil {
			t.Errorf("%s is still there after uninstall", gone)
		}
	}
	for _, kept := range []string{"var/lib/docker/volumes/a-staging-node", "etc/loopscale-prod/secrets/ghcr-pull.json"} {
		if _, err := os.Stat(h.path(kept)); err != nil {
			t.Errorf("uninstall removed %s, which is not production's: %v", kept, err)
		}
	}
	calls := h.stub.calls()
	dockerCallsOnlyRead(t, calls)
	if strings.Contains(calls, "docker ") {
		t.Errorf("uninstall called Docker at all:\n%s", calls)
	}
	if !strings.Contains(calls, "ufw --force delete 4\nufw --force delete 3\n") {
		t.Errorf("uninstall did not delete the production rules 4 and 3, last first:\n%s", calls)
	}
	for _, n := range []string{"delete 1", "delete 2"} {
		if strings.Contains(calls, "ufw --force "+n+"\n") {
			t.Errorf("uninstall deleted a staging ufw rule (%s):\n%s", n, calls)
		}
	}
	if !strings.Contains(calls, "umount "+h.path("run/k3s/containerd/shm")) || strings.Contains(calls, "overlay2") {
		t.Errorf("uninstall unmounted something other than k3s's own mounts:\n%s", calls)
	}
	restored := h.stub.file("iptables-restored")
	for _, kept := range []string{":DOCKER-USER", "-A FORWARD -j DOCKER-USER", "--dport 4789 -j DROP"} {
		if !strings.Contains(restored, kept) {
			t.Errorf("uninstall dropped a rule that is not k3s's (%q):\n%s", kept, restored)
		}
	}
	for _, gone := range []string{"KUBE-FORWARD", "FLANNEL-FWD"} {
		if strings.Contains(restored, gone) {
			t.Errorf("uninstall kept k3s's chain %s:\n%s", gone, restored)
		}
	}
}
