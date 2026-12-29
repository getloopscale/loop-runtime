// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"testing"
)

// LOOP_RUNTIME_DELIVERY_PLANE=none starts an API with no build cluster and no cell (#1912).
// Only prod-host runs that way. The chart passes the variable only when an environment sets
// config.deliveryPlane, and every other environment, staging, preprod and the AWS ones among
// them, sets nothing and keeps its cells.

// deliveryPlaneByEnvironment is the delivery plane each environment names; an environment
// absent from it names none and boots with cells.
var deliveryPlaneByEnvironment = map[string]string{
	"prod-host": "none",
}

func TestTheAPIChartPassesTheDeliveryPlaneOnlyWhenSet(t *testing.T) {
	chart := uniqueChart(t, "loop-runtime-api")

	config := renderedObject(t, renderChart(t, chart, "loop-runtime-api", nil), "ConfigMap", "loop-runtime-api")
	if got, set := dig(config, "data").(map[string]any)["LOOP_RUNTIME_DELIVERY_PLANE"]; set {
		t.Errorf("without config.deliveryPlane the chart sets LOOP_RUNTIME_DELIVERY_PLANE=%v; an install with cells must name nothing", got)
	}

	rendered := renderChart(t, chart, "loop-runtime-api", map[string]string{"config.deliveryPlane": "none"})
	config = renderedObject(t, rendered, "ConfigMap", "loop-runtime-api")
	if got := dig(config, "data", "LOOP_RUNTIME_DELIVERY_PLANE"); got != "none" {
		t.Errorf("config.deliveryPlane=none: LOOP_RUNTIME_DELIVERY_PLANE = %v, want none", got)
	}
}

func TestOnlyProdHostRunsTheAPIWithoutADeliveryPlane(t *testing.T) {
	checked := map[string]bool{}
	for _, env := range helmfileEnvironments(t) {
		t.Run(env, func(t *testing.T) {
			if !installsRelease(t, "core.helmfile.yaml.gotmpl", env, "loop-runtime-api") {
				return
			}
			values := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "loop-runtime-api", environmentOutputs(env)...)
			got, _ := dig(values, "config", "deliveryPlane").(string)
			if want := deliveryPlaneByEnvironment[env]; got != want {
				t.Errorf("config.deliveryPlane = %q, want %q", got, want)
			}
			checked[env] = true
		})
	}
	for _, env := range []string{"staging", "preprod"} {
		if !checked[env] {
			t.Errorf("%s was not checked: the proof that it keeps its cells would pass vacuously", env)
		}
	}
}

// installsRelease reports whether a helmfile installs the release in an environment.
func installsRelease(t *testing.T, helmfile, env, release string) bool {
	t.Helper()
	out := helmfileRun(t, environmentOutputs(env), "-f", "infra/helmfile/"+helmfile, "-e", env, "list", "--output=json")
	var listed []listedRelease
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("decode helmfile list output: %v\n%s", err, truncate(out, 500))
	}
	for _, r := range listed {
		if r.Name == release {
			return r.Installed
		}
	}
	return false
}
