// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The second staging host runs staging's zone c and the single host production side by side.
// Staging's containers there run in a capped slice (zone-host.sh isolate), production's pods
// keep memory under contention (prod-host.sh reserve), and the staging host reads the zone
// host's pressure through a node exporter on the tunnel (zone-host.sh exporter).

// zoneEnd writes the state link leaves behind, as the zone end (10.78.0.2) or the staging end.
func zoneEnd(t *testing.T, root, self string) {
	t.Helper()
	dir := filepath.Join(root, "etc/loop-runtime-staging")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	state := "LINK_SELF=" + self + "\nLINK_PEER=10.78.0.1\nVPC_CIDR=10.40.0.0/16\nVPC_NETWORK_MTU=1370\n"
	if err := os.WriteFile(filepath.Join(dir, "zone-link.env"), []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIsolateCapsTheStagingContainersOfTheZoneHost(t *testing.T) {
	s := newClusterStub(t, zoneHostCommands, map[string]string{})
	root := t.TempDir()
	zoneEnd(t, root, "10.78.0.2")
	daemon := filepath.Join(root, "etc/docker/daemon.json")
	if err := os.MkdirAll(filepath.Dir(daemon), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daemon, []byte(`{"log-driver": "json-file", "registry-mirrors": ["https://mirror.example"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if out, err := s.runArgs("zone-host/zone-host.sh", []string{"isolate"}, "HOST_ROOT="+root); err != nil {
			t.Fatalf("isolate: %v\n%s", err, out)
		}
	}
	slice := readFile(t, filepath.Join(root, "etc/systemd/system/loopscale-staging.slice"))
	for _, want := range []string{"CPUQuota=400%", "CPUWeight=50", "MemoryHigh=12G", "MemoryMax=14G", "IOWeight=50"} {
		if !strings.Contains(slice, want+"\n") {
			t.Errorf("loopscale-staging.slice lacks %s:\n%s", want, slice)
		}
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(readFile(t, daemon)), &config); err != nil {
		t.Fatal(err)
	}
	if config["cgroup-parent"] != "loopscale-staging.slice" {
		t.Errorf("daemon.json cgroup-parent = %v, want loopscale-staging.slice", config["cgroup-parent"])
	}
	if config["log-driver"] != "json-file" || config["registry-mirrors"] == nil {
		t.Errorf("isolate dropped the engine's other settings: %v", config)
	}
	calls := s.calls()
	if !strings.Contains(calls, "systemctl start loopscale-staging.slice") {
		t.Errorf("isolate did not start the slice:\n%s", calls)
	}
	if strings.Contains(calls, "restart docker") || strings.Contains(calls, "docker ") {
		t.Errorf("isolate touched the engine or its containers, which the owner restarts in a window:\n%s", calls)
	}
}

func TestIsolateAndExporterRefuseTheStagingHost(t *testing.T) {
	for _, command := range []string{"isolate", "exporter"} {
		s := newClusterStub(t, zoneHostCommands, map[string]string{})
		root := t.TempDir()
		zoneEnd(t, root, "10.78.0.1")
		out, err := s.runArgs("zone-host/zone-host.sh", []string{command}, "HOST_ROOT="+root)
		if err == nil || !strings.Contains(out, "runs on the zone host only") {
			t.Errorf("%s ran on the staging end of the tunnel: %v\n%s", command, err, out)
		}
		if _, err := os.Stat(filepath.Join(root, "etc/systemd/system")); err == nil {
			t.Errorf("%s wrote units on the staging host", command)
		}
	}
}

func TestTheExporterServesPressureOnTheTunnelToTheStagingHostOnly(t *testing.T) {
	s := newClusterStub(t, zoneHostCommands, map[string]string{})
	root := t.TempDir()
	zoneEnd(t, root, "10.78.0.2")
	if out, err := s.runArgs("zone-host/zone-host.sh", []string{"exporter"}, "HOST_ROOT="+root); err != nil {
		t.Fatalf("exporter: %v\n%s", err, out)
	}
	args := readFile(t, filepath.Join(root, "etc/default/prometheus-node-exporter"))
	for _, want := range []string{"--web.listen-address=10.78.0.2:9100", "--collector.disable-defaults", "--collector.pressure",
		// host2-gate.sh measures the pressure over the exporter's own clock, node_time_seconds.
		"--collector.time"} {
		if !strings.Contains(args, want) {
			t.Errorf("the exporter's arguments lack %s: %s", want, args)
		}
	}
	dropIn := readFile(t, filepath.Join(root, "etc/systemd/system/prometheus-node-exporter.service.d/50-zone-tunnel.conf"))
	if !strings.Contains(dropIn, "After=wg-quick@wg-hosts.service") {
		t.Errorf("the exporter does not wait for the tunnel its address lives on:\n%s", dropIn)
	}
	calls := s.calls()
	if !strings.Contains(calls, "ufw allow in on wg-hosts proto tcp from 10.78.0.1 to 10.78.0.2 port 9100") {
		t.Errorf("the exporter's port is not opened to the staging host's tunnel address alone:\n%s", calls)
	}
}

func TestProdHostReserveKeepsMemoryForProductionsPods(t *testing.T) {
	h := newProdHost(t, map[string]string{"active": ""})
	out, err := h.run("reserve")
	if err != nil {
		t.Fatalf("reserve: %v\n%s", err, out)
	}
	dropIn := readFile(t, h.path("etc/systemd/system/kubepods.slice.d/50-loopscale-prod-reserve.conf"))
	if !strings.Contains(dropIn, "[Slice]\nMemoryLow=8G\n") {
		t.Errorf("kubepods.slice drop-in:\n%s", dropIn)
	}
	if !strings.Contains(h.stub.calls(), "systemctl set-property --runtime kubepods.slice MemoryLow=8G") {
		t.Errorf("reserve did not apply the reserve to the running slice:\n%s", h.stub.calls())
	}
}

// gibibytes reads a systemd size such as 14G or 8G.
func gibibytes(t *testing.T, size string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimSuffix(size, "G"))
	if err != nil || !strings.HasSuffix(size, "G") {
		t.Fatalf("%q is not a size in G", size)
	}
	return n
}

func scriptVar(t *testing.T, script, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `=(\S+)$`).FindStringSubmatch(readFile(t, filepath.Join(repoRoot(), script)))
	if m == nil {
		t.Fatalf("%s sets no %s", script, name)
	}
	return m[1]
}

// The zone host has 8 CPUs and 31 GiB (2026-12-31). Staging may take half the CPUs at most,
// and staging's cap plus production's reserve leave room for the machine itself.
func TestTheStagingCapAndTheProductionReserveFitTheZoneHost(t *testing.T) {
	const cpus, memoryGiB = 8, 31
	quota := scriptVar(t, "infra/staging/zone-host/zone-host.sh", "STAGING_SLICE_CPU_QUOTA")
	percent, err := strconv.Atoi(strings.TrimSuffix(quota, "%"))
	if err != nil {
		t.Fatal(err)
	}
	if percent > cpus*100/2 {
		t.Errorf("the staging slice may take %s of %d CPUs, more than half", quota, cpus)
	}
	stagingMax := gibibytes(t, scriptVar(t, "infra/staging/zone-host/zone-host.sh", "STAGING_SLICE_MEMORY_MAX"))
	prodLow := gibibytes(t, scriptVar(t, "infra/prod-host/prod-host.sh", "PODS_MEMORY_LOW"))
	if left := memoryGiB - stagingMax - prodLow; left < 4 {
		t.Errorf("staging's %d GiB and production's %d GiB leave %d GiB of %d to the machine and k3s", stagingMax, prodLow, left, memoryGiB)
	}
}
