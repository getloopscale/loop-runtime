// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// infra/staging/host2-gate.sh lets the validate run groups beyond the staging host's own
// places only while the zone host, which also runs production, shows no pressure and
// production answers fast. Under pressure it cordons the zone's nodes, and when the pressure
// stays it deletes the build pods still there.

// host2GateCommands: curl answers the exporter from $STUB/cpu and $STUB/memory (the percent of
// each 10 s of the exporter's clock some task waited) and production from $STUB/prod (an HTTP
// code and the seconds to the request sent and to the first byte); kubectl has one node of the
// zone in every cluster.
var host2GateCommands = map[string]string{
	"curl": `url="${!#}"
if [[ $url == *metrics ]]; then
  [[ -f $STUB/exporter-down ]] && { echo "curl: (7) Failed to connect" >&2; exit 7; }
  n=$(( $(cat "$STUB/n" 2>/dev/null || echo 0) + 1 )); echo "$n" >"$STUB/n"
  awk -v n="$n" -v c="$(cat "$STUB/cpu")" -v m="$(cat "$STUB/memory")" 'BEGIN {
    printf "node_time_seconds %d\nnode_pressure_cpu_waiting_seconds_total %.3f\nnode_pressure_memory_waiting_seconds_total %.3f\n", n * 10, n * c / 10, n * m / 10 }'
  exit 0
fi
if [[ -f $STUB/prod-seq ]]; then
  # One answer per request, in turn.
  k=$(( $(cat "$STUB/k" 2>/dev/null || echo 0) + 1 )); echo "$k" >"$STUB/k"
  sed -n "$(( (k - 1) % $(wc -l <"$STUB/prod-seq") + 1 ))p" "$STUB/prod-seq"
  exit 0
fi
cat "$STUB/prod"`,
	"kubectl": `echo "kubectl $*" >>"$STUB/calls"
case "$*" in
  *"get nodes -l topology.kubernetes.io/zone=us-east-1c -o name") echo "node/ip-c-${2}" ;;
esac`,
	"alarm": `echo "alarm $1" >>"$STUB/calls"`,
	// The zone host's engine holds two staging node containers and one that is not staging's.
	"docker": `echo "docker $*" >>"$STUB/calls"
case "$*" in
  "--host ssh://loopscale-zone@10.78.0.2 ps --filter name=eks-us-east-1-loop-runtime-staging- --format {{.Names}}")
    printf 'eks-us-east-1-loop-runtime-staging-cell-1-i-7\neks-us-east-1-loop-runtime-staging-build-i-10\nnot-eks-us-east-1-loop-runtime-staging-x\n' ;;
  "--host ssh://loopscale-zone@10.78.0.2 update --cpus "*) ;;
  *) echo "unexpected docker $*" >&2; exit 99 ;;
esac`,
}

type host2Gate struct {
	stub  clusterStub
	state string
}

func newHost2Gate(t *testing.T) host2Gate {
	t.Helper()
	g := host2Gate{stub: newClusterStub(t, host2GateCommands, map[string]string{}), state: t.TempDir()}
	g.set("cpu", "1")
	g.set("memory", "0")
	g.set("prod", "200 0.020 0.080")
	return g
}

func (g host2Gate) set(name, value string) {
	g.stub.t.Helper()
	if err := os.WriteFile(filepath.Join(g.stub.dir, name), []byte(value), 0o644); err != nil {
		g.stub.t.Fatal(err)
	}
}

// run runs one command of the gate and returns its output and whether it exited 0.
func (g host2Gate) run(command string) (string, bool) {
	g.stub.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/host2-gate.sh"), command)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(g.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+g.stub.dir,
		"HOST2_GATE_STATE_DIR="+g.state, "HOST2_GATE_SAMPLE_SECONDS=0", "HOST2_GATE_PROD_PROBES=3",
		"HOST2_GATE_BASELINE_PROBES=3", "HOST2_GATE_ALARM_CMD=alarm")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
			g.stub.t.Fatalf("host2-gate.sh %s: %v\n%s", command, err, out)
		}
	}
	return string(out), err == nil
}

func (g host2Gate) calls() string { return g.stub.calls() }

func TestTheHost2GateLetsGroupsInWhileTheZoneHostAndProductionAreQuiet(t *testing.T) {
	g := newHost2Gate(t)
	out, open := g.run("check")
	if !open {
		t.Fatalf("the gate held with no pressure and a fast production:\n%s", out)
	}
	if strings.Contains(g.calls(), "cordon") {
		t.Errorf("the gate cordoned with no pressure:\n%s", g.calls())
	}
}

func TestTheHost2GateHoldsAndCordonsOnEverySignOfPressure(t *testing.T) {
	cases := map[string]struct{ file, value, reason string }{
		"cpu":       {"cpu", "35", "the zone host's CPU pressure is 35.0%, above 20%"},
		"memory":    {"memory", "5", "the zone host's memory pressure is 5.0%, above 2%"},
		"slow":      {"prod", "200 0.020 0.950", "production's slowest answer took 930 ms, above 800 ms"},
		"errors":    {"prod", "503 0.020 0.040", "production answered 503"},
		"no answer": {"prod", "000 0 0", "production answered 000"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			g := newHost2Gate(t)
			g.set(c.file, c.value)
			out, open := g.run("check")
			if open {
				t.Fatalf("the gate let groups in:\n%s", out)
			}
			if !strings.Contains(out, c.reason) {
				t.Errorf("the hold does not say %q:\n%s", c.reason, out)
			}
			for _, context := range []string{"build", "cell-0", "cell-1"} {
				if !strings.Contains(g.calls(), "kubectl --context "+context+" cordon node/ip-c-"+context) {
					t.Errorf("the zone's node in %s was not cordoned:\n%s", context, g.calls())
				}
			}
		})
	}
}

// A gate that cannot see the zone host holds, as it would under pressure.
func TestTheHost2GateHoldsWhenItCannotReadTheZoneHost(t *testing.T) {
	g := newHost2Gate(t)
	g.set("exporter-down", "")
	out, open := g.run("check")
	if open || !strings.Contains(out, "cannot read the zone host's pressure") {
		t.Errorf("the gate let groups in without reading the zone host:\n%s", out)
	}
}

func TestTheHost2GateHoldsOnTwiceTheBaselineLatency(t *testing.T) {
	g := newHost2Gate(t)
	g.set("prod", "200 0.020 0.070")
	if out, err := g.run("baseline"); !err {
		t.Fatalf("baseline: %s", out)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(g.state, "baseline-ms"))); got != "50" {
		t.Fatalf("baseline is %q ms, want 50", got)
	}
	g.set("prod", "200 0.020 0.140")
	out, open := g.run("check")
	if open || !strings.Contains(out, "more than twice its 50 ms baseline") {
		t.Errorf("the gate let groups in with production at 120 ms over a 50 ms baseline:\n%s", out)
	}
}

// A cordon leaves the builds already on the zone host running: once the pressure outlasts it,
// the node containers are held to fewer CPUs, and only when the pressure outlasts that too are
// the builds deleted, once, with an alarm.
func TestTheHost2GateHoldsTheZonesCPUsThenDrainsItsBuildsWhenThePressureStays(t *testing.T) {
	g := newHost2Gate(t)
	g.set("cpu", "40")
	hold := "docker --host ssh://loopscale-zone@10.78.0.2 update --cpus 1 "
	drain := "kubectl --context build delete pods --all-namespaces -l workflows.argoproj.io/workflow --field-selector spec.nodeName=ip-c-build --wait=false"
	for reading := 1; reading <= 3; reading++ {
		g.run("check")
		if strings.Contains(g.calls(), "update --cpus") || strings.Contains(g.calls(), "delete pods") {
			t.Fatalf("the gate went past the cordon after %d readings, before it had 3 readings to work:\n%s", reading, g.calls())
		}
	}
	g.run("check")
	for _, name := range []string{"eks-us-east-1-loop-runtime-staging-cell-1-i-7", "eks-us-east-1-loop-runtime-staging-build-i-10"} {
		if !strings.Contains(g.calls(), hold+name+"\n") {
			t.Errorf("the 4th reading under pressure did not hold %s to 1 CPU:\n%s", name, g.calls())
		}
	}
	if strings.Contains(g.calls(), "update --cpus 1 not-") {
		t.Errorf("the gate held a container that is not a staging node:\n%s", g.calls())
	}
	if strings.Contains(g.calls(), "delete pods") {
		t.Fatalf("the builds were deleted together with the CPU hold:\n%s", g.calls())
	}
	for reading := 5; reading <= 6; reading++ {
		g.run("check")
		if strings.Contains(g.calls(), "delete pods") {
			t.Fatalf("the builds were deleted at reading %d, before the CPU hold had 3 readings to work:\n%s", reading, g.calls())
		}
	}
	out, _ := g.run("check")
	if !strings.Contains(g.calls(), drain) || !strings.Contains(g.calls(), "alarm host2-gate-drained") {
		t.Fatalf("the 7th reading under pressure did not drain the zone's builds and raise the alarm:\n%s\n%s", out, g.calls())
	}
	g.run("check")
	if n := strings.Count(g.calls(), "delete pods"); n != 1 {
		t.Errorf("the builds were deleted %d times, want once", n)
	}
	for _, other := range []string{"cell-0 delete", "cell-1 delete"} {
		if strings.Contains(g.calls(), other) {
			t.Errorf("the gate deleted pods outside the build cluster (%s):\n%s", other, g.calls())
		}
	}
}

// Once the pressure is gone the held containers get their CPUs back with the uncordon.
func TestTheHost2GateGivesTheCPUsBackWhenItReopens(t *testing.T) {
	g := newHost2Gate(t)
	g.set("cpu", "40")
	for range 4 {
		g.run("check")
	}
	g.set("cpu", "0")
	for range 3 {
		g.run("check")
	}
	if !strings.Contains(g.calls(), "docker --host ssh://loopscale-zone@10.78.0.2 update --cpus 0 eks-us-east-1-loop-runtime-staging-cell-1-i-7") {
		t.Errorf("the node containers did not get their CPUs back:\n%s", g.calls())
	}
	if out, open := g.run("check"); !open {
		t.Errorf("the gate stayed shut:\n%s", out)
	}
}

func TestTheHost2GateReopensAfterThreeQuietReadings(t *testing.T) {
	g := newHost2Gate(t)
	g.set("memory", "9")
	g.run("check")
	g.set("memory", "0")
	for reading := 1; reading <= 2; reading++ {
		if out, open := g.run("check"); open || strings.Contains(g.calls(), "uncordon") {
			t.Fatalf("the gate reopened after %d quiet readings:\n%s", reading, out)
		}
	}
	out, open := g.run("check")
	if !open {
		t.Fatalf("the gate stayed shut after 3 quiet readings:\n%s", out)
	}
	for _, context := range []string{"build", "cell-0", "cell-1"} {
		if !strings.Contains(g.calls(), "kubectl --context "+context+" uncordon node/ip-c-"+context) {
			t.Errorf("the zone's node in %s was not uncordoned:\n%s", context, g.calls())
		}
	}
}

func TestTheHost2GateReleaseUncordonsAndOpens(t *testing.T) {
	g := newHost2Gate(t)
	g.set("cpu", "50")
	g.run("check")
	g.set("cpu", "0")
	if out, ok := g.run("release"); !ok {
		t.Fatalf("release: %s", out)
	}
	if !strings.Contains(g.calls(), "kubectl --context cell-1 uncordon node/ip-c-cell-1") {
		t.Errorf("release did not uncordon:\n%s", g.calls())
	}
	if out, open := g.run("check"); !open {
		t.Errorf("the gate was not open after release:\n%s", out)
	}
}

// Production's answers vary by a few tens of milliseconds at rest: the gate compares the slowest
// of a reading with the tail of the baseline, not with its median, or a quiet production would
// hold the groups.
func TestTheHost2GateBaselineKeepsTheTailOfProductionsAnswers(t *testing.T) {
	g := newHost2Gate(t)
	// Nine answers of 20 to 28 ms and one of 50 ms: the median is 24, the tail 50.
	g.set("prod-seq", "200 0.010 0.030\n200 0.010 0.031\n200 0.010 0.032\n200 0.010 0.033\n200 0.010 0.034\n"+
		"200 0.010 0.035\n200 0.010 0.036\n200 0.010 0.037\n200 0.010 0.038\n200 0.010 0.060\n")
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/host2-gate.sh"), "baseline")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(g.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+g.stub.dir,
		"HOST2_GATE_STATE_DIR="+g.state, "HOST2_GATE_BASELINE_PROBES=10")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("baseline: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(g.state, "baseline-ms"))); got != "50" {
		t.Fatalf("baseline is %q ms, want the tail of the answers, 50", got)
	}
	if err := os.Remove(filepath.Join(g.stub.dir, "prod-seq")); err != nil {
		t.Fatal(err)
	}
	g.set("prod", "200 0.010 0.100")
	if out, open := g.run("check"); !open {
		t.Errorf("a 90 ms answer held the groups, under twice the 50 ms tail:\n%s", out)
	}
}
