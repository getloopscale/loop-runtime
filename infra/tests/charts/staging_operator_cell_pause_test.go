// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"strings"
	"testing"
)

// stagingOutputsForCell is stagingOutputs with the cell context set to cell.
func stagingOutputsForCell(cell string) []string {
	var env []string
	for _, kv := range stagingOutputs {
		if !strings.HasPrefix(kv, "LOOP_RUNTIME_CELL_CONTEXT=") {
			env = append(env, kv)
		}
	}
	return append(env, "LOOP_RUNTIME_CELL_CONTEXT="+cell)
}

// A cell that delivers by operator pauses an app by sending its routes to the paused
// responder through the ExternalName Service `paused` of the app's namespace. That name
// resolves to loop-runtime-paused in loop-runtime-system, so the responder runs on every
// operator cell, from the same build of the cell operator, and on no GitOps cell.
func TestStagingRunsThePausedResponderOnTheOperatorCellOnly(t *testing.T) {
	cell1 := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies",
		"charts/loop-runtime-admission-policies", stagingOutputsForCell("cell-1")...)
	responder := renderedObject(t, cell1, "Deployment", "loop-runtime-paused")
	if responder == nil {
		t.Fatal("cell-1 delivers by operator and runs no paused responder: a paused app's routes would point at a Service with no endpoint")
	}
	if got := fmt.Sprint(dig(responder, "spec", "replicas")); got != "2" {
		t.Errorf("the paused responder runs %s replicas, want 2", got)
	}
	container := dig(responder, "spec", "template", "spec", "containers", 0)
	if args := fmt.Sprint(dig(container, "args")); !strings.Contains(args, "--controller=paused-responder") {
		t.Errorf("the paused responder runs with args %s, want --controller=paused-responder", args)
	}
	if image := fmt.Sprint(dig(container, "image")); !strings.HasPrefix(image, "ghcr.io/getloopscale/loopruntime-cell-operator:develop-") {
		t.Errorf("the paused responder runs %s, want the pinned cell operator", image)
	}
	if renderedObject(t, cell1, "Service", "loop-runtime-paused") == nil {
		t.Error("cell-1 has no Service loop-runtime-paused for the `paused` ExternalName to resolve to")
	}

	cell0 := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies",
		"charts/loop-runtime-admission-policies", stagingOutputsForCell("cell-0")...)
	if len(renderedObjectsOfKind(t, cell0, "Deployment")) == 0 {
		t.Fatal("the cell-0 render holds no Deployment at all: the absence below would hold for the wrong reason")
	}
	if renderedObject(t, cell0, "Deployment", "loop-runtime-paused") != nil {
		t.Error("cell-0 delivers by GitOps and runs a paused responder nothing routes to")
	}
}
