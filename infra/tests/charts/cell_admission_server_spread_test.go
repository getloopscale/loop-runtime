// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/gruntwork-io/terratest/modules/k8s"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
)

// The barrier's and the paused responder's pods spread over nodes and zones by the pods of
// their own revision (matchLabelKeys pod-template-hash), and a pod that would share a node or a
// zone with another of its revision waits instead (#1889). Without the revision key the pods of
// the ReplicaSet a rollout is replacing count too, and the new ones can end two on one node:
// staging cell-1 at 6ca6ddc. operators/internal/kindspread proves the placement in a cluster.
func TestTheCellAdmissionServersSpreadByRevisionOverNodesAndZones(t *testing.T) {
	chart := filepath.Join(repoRoot(t), "charts", "loop-runtime-admission-policies")
	opts := renderOptions(t, chart, map[string]string{
		"cellBarrier.enabled": "true", "cellBarrier.image.tag": "test",
		"pausedResponder.enabled": "true", "pausedResponder.image.tag": "test",
	}, nil)
	// The cell helmfile installs the chart in cosign-system; the barrier refuses default.
	opts.KubectlOptions = k8s.NewKubectlOptions("", "", "cosign-system")
	rendered := chartrender.RenderTemplate(t, opts, chart, "admission-policies", nil)
	for _, name := range []string{"loop-runtime-barrier", "loop-runtime-paused"} {
		server := renderedObject(t, rendered, "Deployment", name)
		if server == nil {
			t.Errorf("the chart renders no Deployment %s", name)
			continue
		}
		constraints, _ := dig(server, "spec", "template", "spec", "topologySpreadConstraints").([]any)
		keys := map[string]bool{}
		for i := range constraints {
			key := fmt.Sprint(dig(server, "spec", "template", "spec", "topologySpreadConstraints", i, "topologyKey"))
			keys[key] = true
			got := map[string]string{
				"whenUnsatisfiable": fmt.Sprint(dig(server, "spec", "template", "spec", "topologySpreadConstraints", i, "whenUnsatisfiable")),
				"nodeTaintsPolicy":  fmt.Sprint(dig(server, "spec", "template", "spec", "topologySpreadConstraints", i, "nodeTaintsPolicy")),
				"maxSkew":           fmt.Sprint(dig(server, "spec", "template", "spec", "topologySpreadConstraints", i, "maxSkew")),
				"matchLabelKeys":    fmt.Sprint(dig(server, "spec", "template", "spec", "topologySpreadConstraints", i, "matchLabelKeys")),
			}
			want := map[string]string{"whenUnsatisfiable": "DoNotSchedule", "nodeTaintsPolicy": "Honor", "maxSkew": "1", "matchLabelKeys": "[pod-template-hash]"}
			for field, w := range want {
				if got[field] != w {
					t.Errorf("%s spreads over %s with %s %s, want %s", name, key, field, got[field], w)
				}
			}
		}
		for _, key := range []string{"kubernetes.io/hostname", "topology.kubernetes.io/zone"} {
			if !keys[key] {
				t.Errorf("%s does not spread over %s: %v", name, key, keys)
			}
		}
		if len(constraints) != 2 {
			t.Errorf("%s has %d spread constraints, want the node's and the zone's", name, len(constraints))
		}
	}
}
