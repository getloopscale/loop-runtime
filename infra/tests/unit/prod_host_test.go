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
// mkfs.xfs marks the image it formats, and blkid reports xfs only for a marked one. A path is
// a mount point when $STUB/mountpoint exists. findmnt --target answers that a path ending in
// /storage is its own mount point and any other sits on its parent's, unless
// $STUB/target-<base name> names another mount point.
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
	// k3s kubectl apply keeps what it is given in $STUB/applied, and kubectl diff keeps it in
	// $STUB/diffed and finds differences (exit 1). The seed Job's conditions
	// are $STUB/job-conditions (no file: the Job does not exist) and its log $STUB/job-logs.
	"k3s": `echo "k3s $*" >>"$STUB/calls"
case "$*" in
  "kubectl apply -f -") cat >"$STUB/applied"; echo "secret/applied" ;;
  "kubectl diff -f -") cat >"$STUB/diffed"; exit 1 ;;
  "kubectl -n loop-runtime-system get job loop-runtime-data-plane-keys "*)
    [[ -f $STUB/job-conditions ]] || { echo "jobs.batch \"loop-runtime-data-plane-keys\" not found" >&2; exit 1; }
    cat "$STUB/job-conditions" ;;
  "kubectl -n loop-runtime-system logs job/loop-runtime-data-plane-keys"*) cat "$STUB/job-logs" 2>/dev/null ;;
esac
exit 0`,
	// helmfile records its arguments with the context and the kubeconfig it was given, and
	// prints a manifest for template.
	"helmfile": `echo "helmfile $* context=${LOOP_RUNTIME_CORE_CONTEXT:-} kubeconfig=${KUBECONFIG:-}" >>"$STUB/calls"
[[ "$*" == *" template"* ]] && echo "kind: Deployment"
exit 0`,
	"findmnt": `if [[ "$*" == *--target* ]]; then
  t="${*: -1}"; b="${t##*/}"
  if [[ -f "$STUB/target-$b" ]]; then cat "$STUB/target-$b"; elif [[ $b == storage ]]; then echo "$t"; else echo "${t%/*}"; fi
else cat "$STUB/mounts" 2>/dev/null || true; fi`,
	"fallocate":  `echo "fallocate $*" >>"$STUB/calls"; : >"${*: -1}"`,
	"mkfs.xfs":   `echo "mkfs.xfs $*" >>"$STUB/calls"; echo XFS-OF-THE-TEST >"${*: -1}"`,
	"blkid":      `grep -q XFS-OF-THE-TEST "${*: -1}" && echo xfs`,
	"mount":      `echo "mount $*" >>"$STUB/calls"; echo "${*: -1}" >>"$STUB/mounted"`,
	"mountpoint": `[[ -f $STUB/mountpoint ]]`,
	"rsync":      `echo "rsync $*" >>"$STUB/calls"`,
	// A loop mount the test made hides nothing, so umount empties the directory it was
	// made on, as the real one shows the empty mount point again.
	"umount": `echo "umount $*" >>"$STUB/calls"
if grep -qxF -- "${*: -1}" "$STUB/mounted" 2>/dev/null; then find "${*: -1}" -mindepth 1 -delete; fi`,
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
	for _, gone := range []string{"var/lib/loopscale-prod", "etc/rancher/k3s", "usr/local/bin/k3s", "etc/systemd/system/loopscale-prod-k3s.service", "etc/systemd/system/kubepods.slice.d"} {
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

// The disks prod-host.sh mounts: production's state, its volumes and its pod logs each on a
// filesystem of its own, so neither side can fill the disk the other runs on.
func TestProdHostDisksGiveProductionItsOwnFilesystems(t *testing.T) {
	h := newProdHost(t, nil)
	if out, err := h.run("install"); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	calls := h.stub.calls()
	for _, want := range []string{
		"fallocate --length 24G " + h.path("var/lib/loopscale-prod-disks/runtime.img.new"),
		"fallocate --length 32G " + h.path("var/lib/loopscale-prod-disks/storage.img.new"),
		"mkfs.xfs -q -L lsp-runtime " + h.path("var/lib/loopscale-prod-disks/runtime.img.new"),
		"mkfs.xfs -q -L lsp-storage " + h.path("var/lib/loopscale-prod-disks/storage.img.new"),
		"systemctl enable --now --quiet var-lib-loopscale\\x2dprod.mount",
		"systemctl enable --now --quiet var-lib-loopscale\\x2dprod-storage.mount var-log-pods.mount",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("install did not run %q:\n%s", want, calls)
		}
	}
	// mkfs.xfs refuses a label longer than 12 characters.
	for _, line := range strings.Split(calls, "\n") {
		if f := strings.Fields(line); len(f) > 3 && f[0] == "mkfs.xfs" && f[2] == "-L" && len(f[3]) > 12 {
			t.Errorf("XFS label %q is longer than the 12 characters mkfs.xfs accepts", f[3])
		}
	}
	if strings.Index(calls, "var-lib-loopscale\\x2dprod.mount") > strings.Index(calls, "systemctl start loopscale-prod-k3s.service") {
		t.Errorf("k3s started before its disks were mounted:\n%s", calls)
	}
	units := h.path("etc/systemd/system")
	for name, want := range map[string][]string{
		`var-lib-loopscale\x2dprod.mount`: {"What=/var/lib/loopscale-prod-disks/runtime.img", "Where=/var/lib/loopscale-prod\n", "Type=xfs", "Options=loop,noatime"},
		`var-lib-loopscale\x2dprod-storage.mount`: {"What=/var/lib/loopscale-prod-disks/storage.img", "Where=/var/lib/loopscale-prod/storage\n", "Type=xfs",
			`Requires=var-lib-loopscale\x2dprod.mount`},
		"var-log-pods.mount":         {"What=/var/lib/loopscale-prod/pod-logs\n", "Where=/var/log/pods\n", "Options=bind", `Requires=var-lib-loopscale\x2dprod.mount`},
		"loopscale-prod-k3s.service": {"RequiresMountsFor=/var/lib/loopscale-prod /var/lib/loopscale-prod/storage /var/log/pods"},
	} {
		b, err := os.ReadFile(filepath.Join(units, name))
		if err != nil {
			t.Errorf("no unit %s: %v", name, err)
			continue
		}
		for _, w := range want {
			if !strings.Contains(string(b), w) {
				t.Errorf("%s lacks %q:\n%s", name, w, b)
			}
		}
	}
	config, err := os.ReadFile(h.path("etc/rancher/k3s/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"container-log-max-size=10Mi", "container-log-max-files=3"} {
		if !strings.Contains(string(config), w) {
			t.Errorf("the kubelet's logs are not capped (%s):\n%s", w, config)
		}
	}
	// A second run, with the disks mounted, leaves the images and their data as they are.
	if err := os.WriteFile(filepath.Join(h.stub.dir, "mountpoint"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.stub.dir, "calls"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run("disks"); err != nil {
		t.Fatalf("disks again: %v\n%s", err, out)
	}
	if c := h.stub.calls(); strings.Contains(c, "mkfs") || strings.Contains(c, "fallocate") {
		t.Errorf("disks formatted again:\n%s", c)
	}
}

func TestProdHostDisksRefuseToFormatAnImageThatHoldsAnotherFilesystem(t *testing.T) {
	h := newProdHost(t, nil)
	img := h.path("var/lib/loopscale-prod-disks/runtime.img")
	if err := os.MkdirAll(filepath.Dir(img), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(img, []byte("an ext4 filesystem with production's data"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := h.run("disks")
	if err == nil || !strings.Contains(out, "refusing to format it") {
		t.Fatalf("disks accepted an image that holds another filesystem: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(img); string(b) != "an ext4 filesystem with production's data" {
		t.Errorf("disks changed the image: %q", b)
	}
	if strings.Contains(h.stub.calls(), "mkfs.xfs -q -L lsp-runtime") {
		t.Errorf("disks formatted the image:\n%s", h.stub.calls())
	}
}

// The logs reach the runtime disk only through the bind's source: a source on the machine's
// disk would put them back beside staging's.
func TestProdHostDisksRefuseALogBindOffTheRuntimeDisk(t *testing.T) {
	h := newProdHost(t, map[string]string{"target-pod-logs": "/\n"})
	out, err := h.run("disks")
	if err == nil || !strings.Contains(out, "is not on the runtime disk") {
		t.Fatalf("disks bound /var/log/pods to a source off the runtime disk: %v\n%s", err, out)
	}
	if strings.Contains(h.stub.calls(), "var-log-pods.mount") {
		t.Errorf("disks mounted the bind anyway:\n%s", h.stub.calls())
	}
}

// An install from before the disks: its state is copied onto them only with k3s stopped,
// and the original stays until drop-pre-disks.
func TestProdHostDisksCopyAnEarlierInstallOntoTheDisks(t *testing.T) {
	h := newProdHost(t, map[string]string{"active": ""})
	for _, p := range []string{"var/lib/loopscale-prod/k3s/server/db/state.db", "var/lib/loopscale-prod/storage/pvc-1/PG_VERSION", "var/log/pods/ns_pod_1/c/0.log"} {
		if err := os.MkdirAll(filepath.Dir(h.path(p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.path(p), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := h.run("disks"); err == nil || !strings.Contains(out, "stop it first") {
		t.Fatalf("disks copied the state of a running k3s: %v\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(h.stub.dir, "active")); err != nil {
		t.Fatal(err)
	}
	// k3s is stopped, but a pod outlived it: its database still writes to the volume.
	procs := h.path("sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/pod-1/cgroup.procs")
	if err := os.MkdirAll(filepath.Dir(procs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(procs, []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run("disks"); err == nil || !strings.Contains(out, "pods are still running") {
		t.Fatalf("disks copied the state while a pod was running: %v\n%s", err, out)
	}
	if err := os.WriteFile(procs, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run("disks"); err != nil {
		t.Fatalf("disks: %v\n%s", err, out)
	}
	calls := h.stub.calls()
	newDir := h.path("var/lib/loopscale-prod-disks/new")
	for _, want := range []string{
		"mount -o loop,noatime " + h.path("var/lib/loopscale-prod-disks/runtime.img") + " " + newDir,
		"mount -o loop,noatime " + h.path("var/lib/loopscale-prod-disks/storage.img") + " " + newDir + "/storage",
		"rsync -aHAX --numeric-ids --exclude=/storage/ " + h.path("var/lib/loopscale-prod") + "/ " + newDir + "/",
		"rsync -aHAX --numeric-ids " + h.path("var/lib/loopscale-prod/storage") + "/ " + newDir + "/storage/",
		"rsync -aHAX --numeric-ids " + h.path("var/log/pods") + "/ " + newDir + "/pod-logs/",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("disks did not run %q:\n%s", want, calls)
		}
	}
	for _, kept := range []string{"var/lib/loopscale-prod.pre-disks/k3s/server/db/state.db", "var/log/pods.pre-disks/ns_pod_1/c/0.log"} {
		if _, err := os.Stat(h.path(kept)); err != nil {
			t.Errorf("the original %s is gone before drop-pre-disks: %v", kept, err)
		}
	}
	if out, err := h.run("drop-pre-disks"); err == nil {
		t.Fatalf("drop-pre-disks removed the originals with the disk not mounted:\n%s", out)
	}
	if err := os.WriteFile(filepath.Join(h.stub.dir, "mountpoint"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run("drop-pre-disks"); err != nil {
		t.Fatalf("drop-pre-disks: %v\n%s", err, out)
	}
	if _, err := os.Stat(h.path("var/lib/loopscale-prod.pre-disks")); err == nil {
		t.Error("drop-pre-disks left the original state")
	}
}

// Stopping the unit leaves the pods running in kubepods.slice; stop ends them, gently first,
// so PostgreSQL shuts down cleanly before anything copies its volume.
func TestProdHostStopEndsThePodsTheUnitLeavesRunning(t *testing.T) {
	t.Setenv("TEST_POD_STOP_SECONDS", "1")
	h := newProdHost(t, map[string]string{"active": ""})
	procs := h.path("sys/fs/cgroup/kubepods.slice/kubepods-burstable.slice/pod-1/cgroup.procs")
	if err := os.MkdirAll(filepath.Dir(procs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(procs, []byte("4242\n4343\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run("stop"); err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	calls := h.stub.calls()
	term, kill := strings.Index(calls, "kill -TERM 4242 4343"), strings.Index(calls, "kill -KILL 4242 4343")
	if term < 0 || kill < 0 || term > kill {
		t.Errorf("stop did not end the pods with SIGTERM, then SIGKILL for what was left:\n%s", calls)
	}
	if !strings.Contains(calls, "systemctl stop loopscale-prod-k3s.service") {
		t.Errorf("stop did not stop the unit:\n%s", calls)
	}
}
