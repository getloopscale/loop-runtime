// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The k6 thresholds and the Sloth SLOs describe the same promises. They drifted apart once:
// the deploy latency SLO allowed 300 s at p95 while k6 passed a run at 600 s, so a load test
// could pass while the SLO it protects was burning (#528). This test evaluates thresholds.js
// with Node, the way k6 sees it after thresholdsFor(level), and compares every shared target
// with the Sloth spec it mirrors.

package unit

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"gopkg.in/yaml.v3"
)

// slothSpec is the part of a Sloth prometheus/v1 file the comparison reads.
type slothSpec struct {
	SLOs []struct {
		Name      string  `yaml:"name"`
		Objective float64 `yaml:"objective"`
		SLI       struct {
			Events struct {
				ErrorQuery string `yaml:"error_query"`
			} `yaml:"events"`
		} `yaml:"sli"`
	} `yaml:"slos"`
}

func readSlothObjective(t *testing.T, file, sloName string) (objective float64, errorQuery string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "sloth", file))
	if err != nil {
		t.Fatal(err)
	}
	var spec slothSpec
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("infra/sloth/%s: %v", file, err)
	}
	for _, slo := range spec.SLOs {
		if slo.Name == sloName {
			return slo.Objective, slo.SLI.Events.ErrorQuery
		}
	}
	t.Fatalf("infra/sloth/%s has no SLO named %q", file, sloName)
	return 0, ""
}

// k6ThresholdsByLevel runs thresholds.js in Node and returns thresholdsFor(level) for every
// level perLevel declares.
func k6ThresholdsByLevel(t *testing.T) map[string]map[string][]string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to evaluate thresholds.js: %v", err)
	}
	path := filepath.Join(repoRoot(), "infra", "tests", "performance", "k6", "scripts", "lib", "thresholds.js")
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	// A data: URL is always loaded as an ES module, whatever the Node version and whatever
	// package.json says, so the file needs no "type": "module" next to it.
	const program = `const src = (await import("node:fs")).readFileSync(process.argv[1], "utf8");
const m = await import("data:text/javascript;base64," + Buffer.from(src).toString("base64"));
const out = {};
for (const level of Object.keys(m.perLevel)) out[level] = m.thresholdsFor(level);
process.stdout.write(JSON.stringify(out));`
	cmd := exec.Command(node, "--input-type=module", "-e", program, abs)
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("evaluate thresholds.js: %v\n%s", err, stderr)
	}
	var levels map[string]map[string][]string
	if err := json.Unmarshal(out, &levels); err != nil {
		t.Fatalf("thresholds.js did not produce a threshold map per level: %v\n%s", err, out)
	}
	if len(levels) == 0 {
		t.Fatal("thresholds.js declares no level in perLevel")
	}
	return levels
}

var (
	percentileExpr = regexp.MustCompile(`^p\((\d+(?:\.\d+)?)\)\s*<\s*(\d+(?:\.\d+)?)$`)
	rateExpr       = regexp.MustCompile(`^rate\s*(<=|>=|<|>)\s*(\d+(?:\.\d+)?)$`)
	leBucket       = regexp.MustCompile(`le="(\d+(?:\.\d+)?)"`)
)

func approxEqual(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// percentileLimit returns the limit set on percentile p, failing when none or two differ.
func percentileLimit(exprs []string, p float64) (float64, error) {
	found := -1.0
	for _, e := range exprs {
		m := percentileExpr.FindStringSubmatch(e)
		if m == nil {
			continue
		}
		got, _ := strconv.ParseFloat(m[1], 64)
		if !approxEqual(got, p) {
			continue
		}
		limit, _ := strconv.ParseFloat(m[2], 64)
		if found >= 0 && !approxEqual(found, limit) {
			return 0, fmt.Errorf("two different limits on p(%g): %v", p, exprs)
		}
		found = limit
	}
	if found < 0 {
		return 0, fmt.Errorf("no p(%g) limit in %v", p, exprs)
	}
	return found, nil
}

// rateBound returns the single rate bound of exprs as operator and value.
func rateBound(exprs []string) (string, float64, error) {
	var op string
	var value float64
	n := 0
	for _, e := range exprs {
		m := rateExpr.FindStringSubmatch(e)
		if m == nil {
			continue
		}
		op = m[1]
		value, _ = strconv.ParseFloat(m[2], 64)
		n++
	}
	if n != 1 {
		return "", 0, fmt.Errorf("want exactly one rate bound, got %d in %v", n, exprs)
	}
	return op, value, nil
}

func TestLoadTestThresholdsMatchTheSLOs(t *testing.T) {
	levels := k6ThresholdsByLevel(t)

	latencyObjective, latencyQuery := readSlothObjective(t, "deploy-latency.yaml", "deploy-latency-5m")
	le := leBucket.FindStringSubmatch(latencyQuery)
	if le == nil {
		t.Fatalf("deploy-latency.yaml error_query names no le bucket: %q", latencyQuery)
	}
	latencySeconds, _ := strconv.ParseFloat(le[1], 64)

	successRates := []struct {
		metric, file, slo string
	}{
		{"loop_runtime_build_succeeded", "build-pipeline.yaml", "build-pipeline-success"},
		{"loop_runtime_app_verified", "deploy-success.yaml", "deploy-success-rate"},
	}
	availabilityObjective, _ := readSlothObjective(t, "api-availability.yaml", "api-availability")

	for level, thresholds := range levels {
		t.Run(level, func(t *testing.T) {
			limit, err := percentileLimit(thresholds["loop_runtime_deploy_duration_ms"], latencyObjective)
			if err != nil {
				t.Errorf("loop_runtime_deploy_duration_ms: %v", err)
			} else if !approxEqual(limit, latencySeconds*1000) {
				t.Errorf("loop_runtime_deploy_duration_ms p(%g) < %g ms, the Sloth SLO says %g%% under %g s",
					latencyObjective, limit, latencyObjective, latencySeconds)
			}

			for _, s := range successRates {
				objective, _ := readSlothObjective(t, s.file, s.slo)
				op, value, err := rateBound(thresholds[s.metric])
				if err != nil {
					t.Errorf("%s: %v", s.metric, err)
					continue
				}
				if op != ">=" || !approxEqual(value, objective/100) {
					t.Errorf("%s: rate%s%g, the Sloth SLO %s says rate>=%g", s.metric, op, value, s.slo, objective/100)
				}
			}

			op, value, err := rateBound(thresholds["loop_runtime_api_server_error"])
			if err != nil {
				t.Errorf("loop_runtime_api_server_error: %v", err)
			} else if op != "<=" || !approxEqual(value, 1-availabilityObjective/100) {
				t.Errorf("loop_runtime_api_server_error: rate%s%g, the Sloth SLO api-availability allows rate<=%g",
					op, value, 1-availabilityObjective/100)
			}
		})
	}
}
