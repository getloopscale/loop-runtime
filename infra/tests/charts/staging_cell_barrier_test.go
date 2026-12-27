// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cellOutputs is stagingOutputs on the cell context cell.
func cellOutputs(cell string) []string {
	var env []string
	for _, kv := range stagingOutputs {
		if !strings.HasPrefix(kv, "LOOP_RUNTIME_CELL_CONTEXT=") {
			env = append(env, kv)
		}
	}
	return append(env, "LOOP_RUNTIME_CELL_CONTEXT="+cell)
}

// Staging serves and registers the write barrier on the cells that deliver by operator
// (cells[].delivery, #1296 and #1538), from the build of the cell operator its delivery agent
// runs, and on no other cell: a GitOps cell keeps Argo CD writing in its tenants' namespaces,
// which the namespace exclusion would refuse.
func TestStagingServesTheBarrierOnTheCellsThatDeliverByOperator(t *testing.T) {
	cell1 := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies", "charts/loop-runtime-admission-policies", cellOutputs("cell-1")...)
	server := renderedObject(t, cell1, "Deployment", "loop-runtime-barrier")
	if server == nil {
		t.Fatal("cell-1, which delivers by operator, serves no barrier")
	}
	if replicas := fmt.Sprint(dig(server, "spec", "replicas")); replicas != "3" {
		t.Errorf("cell-1's barrier runs %s replicas, want 3", replicas)
	}
	agent := renderedObject(t, cell1, "Deployment", "loop-runtime-delivery-agent")
	if agent == nil {
		t.Fatal("cell-1 runs no delivery agent")
	}
	image := fmt.Sprint(dig(server, "spec", "template", "spec", "containers", 0, "image"))
	if want := fmt.Sprint(dig(agent, "spec", "template", "spec", "containers", 0, "image")); image != want {
		t.Errorf("the barrier runs %s, want the delivery agent's build %s", image, want)
	}
	if !strings.HasPrefix(image, "ghcr.io/getloopscale/loopruntime-cell-operator:develop-") {
		t.Errorf("the barrier runs %s, want the pinned cell operator", image)
	}
	if pdb := renderedObject(t, cell1, "PodDisruptionBudget", "loop-runtime-barrier"); pdb == nil || fmt.Sprint(dig(pdb, "spec", "minAvailable")) != "2" {
		t.Errorf("cell-1's barrier has the disruption budget %v, want minAvailable 2", pdb)
	}
	for _, name := range []string{"loop-runtime-barrier", "loop-runtime-barrier-cleanup", "loop-runtime-namespace-exclusion", "loop-runtime-scale-guard"} {
		if renderedObject(t, cell1, "ValidatingWebhookConfiguration", name) == nil {
			t.Errorf("cell-1 does not register %s", name)
		}
	}

	cell0 := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies", "charts/loop-runtime-admission-policies", cellOutputs("cell-0")...)
	if renderedObject(t, cell0, "Deployment", "loop-runtime-barrier") != nil {
		t.Error("cell-0, which delivers through GitOps, serves the barrier")
	}
	for _, name := range []string{"loop-runtime-barrier", "loop-runtime-barrier-cleanup", "loop-runtime-namespace-exclusion", "loop-runtime-scale-guard"} {
		if renderedObject(t, cell0, "ValidatingWebhookConfiguration", name) != nil {
			t.Errorf("cell-0, which delivers through GitOps, registers %s", name)
		}
	}
}

// A cell with a delivery identity is one that delivers by operator, and the other way round:
// the agent claims commands only where the barrier fences the operator. A cell named by one
// list and not the other fails the render instead of running half of the delivery.
func TestStagingRefusesADeliveryIdentityOnACellThatDoesNotDeliverByOperator(t *testing.T) {
	for name, cells := range map[string]string{
		"a GitOps cell with an identity":        "[cell-0, cell-1]",
		"an operator cell with no identity":     "[cell-0]",
		"an operator cell left out of the list": "[]",
	} {
		t.Run(name, func(t *testing.T) {
			values := filepath.Join(t.TempDir(), "cells.yaml")
			if err := os.WriteFile(values, []byte("cellIdentity:\n  cells: "+cells+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, stderr, err := helmfileRunResult(t, cellOutputs("cell-1"),
				"-f", "infra/helmfile/cell.helmfile.yaml.gotmpl", "-e", "staging", "--selector", "name=admission-policies",
				"--state-values-file", values, "template")
			if err == nil {
				t.Fatalf("the cell helmfile renders with cellIdentity.cells %s", cells)
			}
			if !strings.Contains(stderr, "cells[].delivery") {
				t.Errorf("the render failed without naming cells[].delivery:\n%s", stderr)
			}
		})
	}
}
