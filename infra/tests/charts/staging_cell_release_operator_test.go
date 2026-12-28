// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"strings"
	"testing"
)

// Staging runs the release operator on the cells that deliver by operator, beside the barrier
// that fences its writes and from the same build of the cell operator, and on no other cell: a
// GitOps cell has no barrier, and Argo CD writes its tenants' namespaces.
func TestStagingRunsTheReleaseOperatorOnTheCellsThatDeliverByOperator(t *testing.T) {
	cell1 := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies", "charts/loop-runtime-admission-policies", cellOutputs("cell-1")...)
	operator := renderedObject(t, cell1, "Deployment", "loop-runtime-release-operator")
	if operator == nil {
		t.Fatal("cell-1, which delivers by operator, runs no release operator")
	}
	container := dig(operator, "spec", "template", "spec", "containers", 0)
	if args := fmt.Sprint(dig(container, "args")); !strings.Contains(args, "--controller=release-operator") {
		t.Errorf("cell-1's release operator runs with %s, want --controller=release-operator", args)
	}
	if sa := fmt.Sprint(dig(operator, "spec", "template", "spec", "serviceAccountName")); sa != "loop-runtime-delivery-operator" {
		t.Errorf("cell-1's release operator runs as %s, want loop-runtime-delivery-operator, the identity the barrier fences", sa)
	}
	barrier := renderedObject(t, cell1, "Deployment", "loop-runtime-barrier")
	if barrier == nil {
		t.Fatal("cell-1 runs the release operator and serves no barrier")
	}
	image := fmt.Sprint(dig(container, "image"))
	if want := fmt.Sprint(dig(barrier, "spec", "template", "spec", "containers", 0, "image")); image != want {
		t.Errorf("the release operator runs %s, want the barrier's build %s", image, want)
	}
	if !strings.HasPrefix(image, "ghcr.io/getloopscale/loopruntime-cell-operator:develop-") {
		t.Errorf("the release operator runs %s, want the pinned cell operator", image)
	}

	cell0 := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies", "charts/loop-runtime-admission-policies", cellOutputs("cell-0")...)
	if renderedObject(t, cell0, "Deployment", "loop-runtime-release-operator") != nil {
		t.Error("cell-0, which delivers through GitOps, runs the release operator")
	}
}
