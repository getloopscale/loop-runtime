// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"encoding/json"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
)

// mountsOf collects every volumeMount of the rendered Workflow, wherever it sits.
func mountsOf(node any, out *[]map[string]any) {
	switch v := node.(type) {
	case map[string]any:
		if mounts, ok := v["volumeMounts"].([]any); ok {
			for _, m := range mounts {
				if mount, ok := m.(map[string]any); ok {
					*out = append(*out, mount)
				}
			}
		}
		for _, child := range v {
			mountsOf(child, out)
		}
	case []any:
		for _, child := range v {
			mountsOf(child, out)
		}
	}
}

// The clone step publishes the source as the directory "source" of the
// workspace volume, by one rename (source-unpack). Every other step sees that
// directory as /workspace, so a step never sees a tree being extracted, nor
// the clone step's private directories and records beside it.
func TestEveryStepSeesOnlyThePublishedSourceAsItsWorkspace(t *testing.T) {
	params := testInfraParams()
	params.CosignAttestEnabled = true
	// Attestation is keyless only: with a key it would put the key on the build pool (#1376).
	params.CosignKeyless, params.Env = true, "development"
	wf, err := NewWorkflowBuilder(params).Build(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := wf.Build()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(rendered)
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	var mounts []map[string]any
	mountsOf(tree, &mounts)
	seen := 0
	for _, m := range mounts {
		if m["name"] != volumeWorkspace {
			continue
		}
		seen++
		if m["subPath"] != workspaceSourceDir || m["mountPath"] != workspaceMountPath {
			t.Errorf("a step mounts the workspace volume as %v, want subPath %q at %s", m, workspaceSourceDir, workspaceMountPath)
		}
	}
	if seen == 0 {
		t.Fatal("no step mounts the workspace volume")
	}
}

// The volume holds the unpacked source, which the extraction budget bounds,
// and what the build writes beside it (dependencies, metadata, SBOMs).
func TestTheWorkspaceVolumeHoldsTheLargestSourceWithRoomToBuild(t *testing.T) {
	const buildRoom = 5 << 30 // dependencies, build outputs, metadata and SBOMs
	size := resource.MustParse(workspacePVCSize)
	if need := archive.DefaultLimits.TotalBytes + buildRoom; size.Value() < need {
		t.Fatalf("workspace volume %s (%d bytes) is under the extraction budget plus room to build (%d bytes)", workspacePVCSize, size.Value(), need)
	}
}
