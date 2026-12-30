// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The gate stands for ci.yml before a push, so its infra part runs every `go test` line ci.yml
// runs in infra/tests, under the same build tags. It ran only the unit and charts shards, and a
// change that broke a helm_render test passed it GREEN (#1973).
func TestTheGateRunsEveryInfraTestLineOfCI(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-job.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var gate []infraTestRun
	for _, line := range executedLines(string(script)) {
		for _, command := range strings.Split(line, "go test ")[1:] {
			gate = append(gate, parseGoTest("gate-job.sh", strings.Fields(command)))
		}
	}
	key := func(r infraTestRun) string {
		tags, patterns := slices.Clone(r.tags), slices.Clone(r.patterns)
		slices.Sort(tags)
		slices.Sort(patterns)
		return strings.Join(tags, ",") + " " + strings.Join(patterns, " ")
	}
	var gateKeys []string
	for _, r := range gate {
		gateKeys = append(gateKeys, key(r))
	}
	checked := 0
	for _, run := range infraTestRuns(t) {
		// The unit and charts shards run as the gate's infra-unit and infra-charts parts, one
		// go test line per shard of their ci-shards.tsv; the matrixissues line is its own job.
		if run.workflow != "ci.yml" || slices.Contains(run.tags, "matrixissues") ||
			!slices.ContainsFunc(run.patterns, func(p string) bool { return p != "./unit/" && p != "./charts/" }) {
			continue
		}
		checked++
		if !slices.Contains(gateKeys, key(run)) {
			t.Errorf("ci.yml runs go test -tags %q %s in infra/tests, and gate-job.sh runs no such line", strings.Join(run.tags, ","), strings.Join(run.patterns, " "))
		}
	}
	if checked == 0 {
		t.Fatal("read no go test line of ci.yml in infra/tests beside the unit and charts shards")
	}
}

// heavy-gate.sh gives the infra suite a job for each of those lines, beside the unit and charts
// shards.
func TestTheGateGivesEachInfraLineOfCIAPart(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).commit()
	out, err := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "heavy-gate.sh"), "parts", "x", g.dir, "HEAD", "infra pkg").CombinedOutput()
	if err != nil {
		t.Fatalf("heavy-gate.sh parts: %v\n%s", err, out)
	}
	if got, want := strings.Fields(string(out)), []string{"infra-unit", "infra-charts", "infra-helm", "infra-other", "pkg"}; !slices.Equal(got, want) {
		t.Errorf("parts of infra pkg = %v, want %v", got, want)
	}
}

// infra-helm runs the render tests behind the helm_render tag, as ci.yml's "Render the charts"
// step does, and a failure there reaches the suite's fails.
func TestTheGateRendersTheChartsBehindTheirTag(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("infra/tests/helm/fixture/render_test.go", "//go:build helm_render\n\npackage fixture\n\nimport \"testing\"\n\nfunc TestRendersUnderTheTag(t *testing.T) { t.Error(\"the chart renders 5 CRDs, want 4\") }\n")
	if out, code := g.commit().job("infra-helm"); code != 0 {
		t.Fatalf("gate-job.sh infra-helm exited %d:\n%s", code, out)
	}
	fails, err := os.ReadFile(filepath.Join(g.dir, "infra-helm.fails"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fails), "--- FAIL: TestRendersUnderTheTag") {
		t.Errorf("infra-helm.fails does not name the render test that failed:\n%s", fails)
	}
}
