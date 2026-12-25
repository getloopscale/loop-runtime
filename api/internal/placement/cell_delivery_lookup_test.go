// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func credentialFor(cellID, delivery string, connected bool) unstructured.Unstructured {
	spec := map[string]any{"cellID": cellID}
	if delivery != "" {
		spec["delivery"] = delivery
	}
	return unstructured.Unstructured{Object: map[string]any{"spec": spec, "status": map[string]any{"connected": connected}}}
}

func TestCellDeliveryIsWhatTheCellsCredentialsSay(t *testing.T) {
	items := []unstructured.Unstructured{
		credentialFor("cell-0", "", true),
		credentialFor("cell-1", "Operator", false),
		credentialFor("cell-2", "GitOps", true),
		credentialFor("cell-3", "Operator", true),
		credentialFor("cell-3", "GitOps", true),
	}
	for _, tt := range []struct {
		cell string
		want CellDelivery
		err  bool
	}{
		{"cell-0", DeliveryGitOps, false},
		{"cell-1", DeliveryOperator, false},
		{"cell-2", DeliveryGitOps, false},
		{"cell-3", "", true},
		{"cell-9", "", true},
	} {
		got, err := cellDeliveryOf(items, tt.cell)
		if got != tt.want || (err != nil) != tt.err {
			t.Errorf("%s: (%q, %v), want %q and an error %v", tt.cell, got, err, tt.want, tt.err)
		}
	}
}
