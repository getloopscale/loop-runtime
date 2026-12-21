// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"slices"
	"testing"
)

// On 2026-12-21 the staging host ran at a load of 31 and both core Traefik replicas missed
// three liveness probes of 2 s in the same minute. The kubelet restarted them together, so the
// console and the API had no ingress for seconds: a build stream was cut at 00:27:50 and the
// load balancer answered 504 on reads it could not connect for. A slow pod is not a dead one.
// Every Traefik release (core and cells, staging and preprod) keeps a replica serving: no CPU
// limit to be throttled by, probes that tolerate a slow host, a disruption budget, and replicas
// spread across nodes. The spread is required where clusters have several nodes, and only
// preferred on staging, whose clusters have one node each, so no replica stays Pending there.
func TestEveryTraefikReleaseSurvivesASlowHost(t *testing.T) {
	type target struct {
		env, helmfile, cell string
		outputs             []string
		spread              string
	}
	var targets []target
	for _, helmfile := range []string{"core.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl"} {
		targets = append(targets, target{"staging", helmfile, "cell-0", stagingOutputs, "ScheduleAnyway"})
		targets = append(targets, target{"preprod", helmfile, "cell-0", preprodOutputs, "DoNotSchedule"})
	}
	for _, tc := range targets {
		t.Run(tc.env+"/"+tc.helmfile, func(t *testing.T) {
			extraEnv := append(slices.Concat(helmfileBuildEnv, tc.outputs), "LOOP_RUNTIME_CELL_CONTEXT="+tc.cell)
			if tc.env == "preprod" {
				extraEnv = slices.Concat(helmfileBuildEnv, preprodOutputsForCell(tc.cell))
			}
			out := renderThirdPartyRelease(t, tc.helmfile, tc.env, "traefik", extraEnv...)

			var deployment map[string]any
			for _, d := range renderedObjectsOfKind(t, out, "Deployment") {
				if dig(d, "metadata", "name") == "traefik" {
					deployment = d
				}
			}
			if deployment == nil {
				t.Fatal("the traefik release renders no Deployment named traefik")
			}
			spec, _ := dig(deployment, "spec", "template", "spec").(map[string]any)
			var container map[string]any
			containers, _ := dig(spec, "containers").([]any)
			for _, c := range containers {
				if m, ok := c.(map[string]any); ok && m["name"] == "traefik" {
					container = m
				}
			}
			if container == nil {
				t.Fatal("the traefik Deployment has no traefik container")
			}

			if limit := dig(container, "resources", "limits", "cpu"); limit != nil {
				t.Errorf("traefik has a CPU limit of %v: a throttled Traefik misses its probes on a busy host", limit)
			}
			if dig(container, "resources", "requests", "cpu") == nil {
				t.Error("traefik requests no CPU")
			}
			memRequest, memLimit := dig(container, "resources", "requests", "memory"), dig(container, "resources", "limits", "memory")
			if memRequest == nil || fmt.Sprint(memRequest) != fmt.Sprint(memLimit) {
				t.Errorf("traefik memory request %v and limit %v, want them equal", memRequest, memLimit)
			}
			for probe, want := range map[string]map[string]int{
				"livenessProbe":  {"timeoutSeconds": 5, "failureThreshold": 6},
				"readinessProbe": {"failureThreshold": 3},
			} {
				for field, value := range want {
					if got := dig(container, probe, field); got != value {
						t.Errorf("traefik %s.%s is %v, want %d", probe, field, got, value)
					}
				}
			}

			constraints, _ := dig(spec, "topologySpreadConstraints").([]any)
			spreadByNode := false
			for _, c := range constraints {
				if dig(c, "topologyKey") == "kubernetes.io/hostname" && dig(c, "whenUnsatisfiable") == tc.spread &&
					dig(c, "maxSkew") == 1 && dig(c, "labelSelector", "matchLabels", "app.kubernetes.io/name") == "traefik" {
					spreadByNode = true
				}
			}
			if !spreadByNode {
				t.Errorf("traefik replicas are not spread across nodes with whenUnsatisfiable %s: %v", tc.spread, constraints)
			}

			budget := false
			for _, pdb := range renderedObjectsOfKind(t, out, "PodDisruptionBudget") {
				if dig(pdb, "spec", "minAvailable") == 1 {
					budget = true
				}
			}
			if !budget {
				t.Error("the traefik release renders no PodDisruptionBudget with minAvailable 1")
			}
		})
	}
}
