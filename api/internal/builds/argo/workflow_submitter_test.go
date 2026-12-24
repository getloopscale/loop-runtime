// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"

	forge "github.com/getloopscale/argo-workflows-go"
	forgemodel "github.com/getloopscale/argo-workflows-go/model"
)

// ---------------------------------------------------------------------------
// Typed status parsing — sidecar false-failure detection via forge helpers
// Tests now use forge.ParseWorkflowStatusFromUnstructured and
// forge.AllPodNodesExitedZero (typed API replaces raw unstructured access).
// ---------------------------------------------------------------------------

func TestParseStatusAndAllPodNodesExitedZero_AllExitZero(t *testing.T) {
	obj := map[string]interface{}{
		"status": map[string]interface{}{
			"phase": "Failed",
			"nodes": map[string]interface{}{
				"dag-node": map[string]interface{}{
					"type": "DAG",
				},
				"pod-1": map[string]interface{}{
					"type":    "Pod",
					"outputs": map[string]interface{}{"exitCode": "0"},
				},
				"pod-2": map[string]interface{}{
					"type":    "Pod",
					"outputs": map[string]interface{}{"exitCode": "0"},
				},
			},
		},
	}
	status, err := forge.ParseWorkflowStatusFromUnstructured(obj)
	if err != nil {
		t.Fatalf("ParseWorkflowStatusFromUnstructured: %v", err)
	}
	if !forge.AllPodNodesExitedZero(status) {
		t.Error("expected true when all pods have exitCode 0")
	}
}

func TestParseStatusAndAllPodNodesExitedZero_OnePodFailed(t *testing.T) {
	obj := map[string]interface{}{
		"status": map[string]interface{}{
			"phase": "Failed",
			"nodes": map[string]interface{}{
				"pod-1": map[string]interface{}{
					"type":    "Pod",
					"outputs": map[string]interface{}{"exitCode": "0"},
				},
				"pod-2": map[string]interface{}{
					"type":    "Pod",
					"outputs": map[string]interface{}{"exitCode": "1"},
				},
			},
		},
	}
	status, err := forge.ParseWorkflowStatusFromUnstructured(obj)
	if err != nil {
		t.Fatalf("ParseWorkflowStatusFromUnstructured: %v", err)
	}
	if forge.AllPodNodesExitedZero(status) {
		t.Error("expected false when a pod has exitCode 1")
	}
}

func TestParseStatusAndAllPodNodesExitedZero_NoStatus(t *testing.T) {
	obj := map[string]interface{}{}
	status, err := forge.ParseWorkflowStatusFromUnstructured(obj)
	if err != nil {
		t.Fatalf("ParseWorkflowStatusFromUnstructured: %v", err)
	}
	if forge.AllPodNodesExitedZero(status) {
		t.Error("expected false when no status exists")
	}
}

func TestParseStatusAndAllPodNodesExitedZero_NoPods(t *testing.T) {
	obj := map[string]interface{}{
		"status": map[string]interface{}{
			"phase": "Failed",
			"nodes": map[string]interface{}{
				"dag-node": map[string]interface{}{
					"type": "DAG",
				},
			},
		},
	}
	status, err := forge.ParseWorkflowStatusFromUnstructured(obj)
	if err != nil {
		t.Fatalf("ParseWorkflowStatusFromUnstructured: %v", err)
	}
	if forge.AllPodNodesExitedZero(status) {
		t.Error("expected false when no Pod-type nodes exist")
	}
}

// CHG-2026-04-25-ATTESTATION-WIRE Phase 2 (AC-2.1): the parser must
// extract `status.nodes[*].outputs.parameters[]` keyed by displayName
// so the API can correlate signature/digest values back to the app
// they belong to.
func TestExtractStepOutputs_ParsesCosignAndBuildkitOutputs(t *testing.T) {
	wf := map[string]interface{}{
		"status": map[string]interface{}{
			"nodes": map[string]interface{}{
				"loop-runtime-build-build-abc-sign-1": map[string]interface{}{
					"type":        "Pod",
					"displayName": "sign-image-api",
					"outputs": map[string]interface{}{
						"parameters": []interface{}{
							map[string]interface{}{"name": "signature", "value": "registry.example.com/org/api:abc@sha256:deadbeef"},
							map[string]interface{}{"name": "digest", "value": "sha256:deadbeef"},
						},
					},
				},
				"loop-runtime-build-build-abc-build-1": map[string]interface{}{
					"type":        "Pod",
					"displayName": "build-image-api",
					"outputs": map[string]interface{}{
						"parameters": []interface{}{
							map[string]interface{}{"name": "digest", "value": "sha256:deadbeef"},
						},
					},
				},
				"loop-runtime-build-build-abc-clone-1": map[string]interface{}{
					"type":        "Pod",
					"displayName": "clone-repo",
					// No outputs declared — must be skipped.
				},
				"loop-runtime-build-build-abc": map[string]interface{}{
					// Workflow root — DAG-type, NOT Pod. Must be skipped
					// even if it has aggregate outputs.
					"type":        "DAG",
					"displayName": "loop-runtime-build",
				},
			},
		},
	}

	got := extractStepOutputs(wf)
	if len(got) != 2 {
		t.Fatalf("expected 2 steps with outputs, got %d: %#v", len(got), got)
	}

	signOutputs, ok := got["sign-image-api"]
	if !ok {
		t.Fatal("missing sign-image-api in extracted outputs")
	}
	if signOutputs["signature"] != "registry.example.com/org/api:abc@sha256:deadbeef" {
		t.Errorf("sign-image-api signature: got %q", signOutputs["signature"])
	}
	if signOutputs["digest"] != "sha256:deadbeef" {
		t.Errorf("sign-image-api digest: got %q", signOutputs["digest"])
	}

	buildOutputs, ok := got["build-image-api"]
	if !ok {
		t.Fatal("missing build-image-api in extracted outputs")
	}
	if buildOutputs["digest"] != "sha256:deadbeef" {
		t.Errorf("build-image-api digest: got %q", buildOutputs["digest"])
	}

	if _, ok := got["clone-repo"]; ok {
		t.Error("clone-repo (no outputs) should not appear in result")
	}
	if _, ok := got["loop-runtime-build"]; ok {
		t.Error("DAG-type root node should not appear in result (only Pod nodes have real outputs)")
	}
}

// A step with a retry strategy is a Retry node over its attempts, and the
// attempt pods are named "<step>(0)", "<step>(1)". Argo copies the outputs of
// the attempt that succeeded to the Retry node, so the step is read there under
// its own name. Signing retries since #440; without this the release would lose
// its signature and digest.
func TestExtractStepOutputs_ReadsARetriedStepUnderItsOwnName(t *testing.T) {
	signed := map[string]interface{}{
		"parameters": []interface{}{
			map[string]interface{}{"name": "signature", "value": "registry.example.com/org/app:abc@sha256:feed"},
			map[string]interface{}{"name": "digest", "value": "sha256:feed"},
		},
	}
	wf := map[string]interface{}{
		"status": map[string]interface{}{
			"nodes": map[string]interface{}{
				"sign":   map[string]interface{}{"type": "Retry", "displayName": "sign-image-app", "outputs": signed},
				"sign-0": map[string]interface{}{"type": "Pod", "displayName": "sign-image-app(0)", "phase": "Failed"},
				"sign-1": map[string]interface{}{"type": "Pod", "displayName": "sign-image-app(1)", "outputs": signed},
			},
		},
	}

	got := extractStepOutputs(wf)

	if got["sign-image-app"]["signature"] != "registry.example.com/org/app:abc@sha256:feed" ||
		got["sign-image-app"]["digest"] != "sha256:feed" {
		t.Errorf("sign-image-app outputs = %#v, want the signature and digest of the attempt that succeeded", got["sign-image-app"])
	}
}

// AC-2.2: legacy/missing inputs MUST NOT panic, MUST return nil
// (so callers can `len() == 0` and degrade gracefully).
func TestExtractStepOutputs_DefensiveAgainstMissingFields(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]interface{}
	}{
		{"nil object", nil},
		{"no status", map[string]interface{}{"spec": map[string]interface{}{}}},
		{"status not a map", map[string]interface{}{"status": "running"}},
		{"no nodes", map[string]interface{}{"status": map[string]interface{}{"phase": "Succeeded"}}},
		{"empty nodes", map[string]interface{}{"status": map[string]interface{}{"nodes": map[string]interface{}{}}}},
		{
			"node missing outputs",
			map[string]interface{}{
				"status": map[string]interface{}{
					"nodes": map[string]interface{}{
						"n1": map[string]interface{}{"type": "Pod", "displayName": "step1"},
					},
				},
			},
		},
		{
			"node outputs not a map",
			map[string]interface{}{
				"status": map[string]interface{}{
					"nodes": map[string]interface{}{
						"n1": map[string]interface{}{"type": "Pod", "displayName": "step1", "outputs": "string"},
					},
				},
			},
		},
		{
			"parameter missing name",
			map[string]interface{}{
				"status": map[string]interface{}{
					"nodes": map[string]interface{}{
						"n1": map[string]interface{}{
							"type":        "Pod",
							"displayName": "step1",
							"outputs": map[string]interface{}{
								"parameters": []interface{}{
									map[string]interface{}{"value": "x"},
								},
							},
						},
					},
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractStepOutputs(tc.obj)
			if len(got) != 0 {
				t.Errorf("expected nil/empty for %q, got %#v", tc.name, got)
			}
		})
	}
}

// AC-2.3: GetStatus consumers must compile (the new field is additive).
// This test is a compile-time guard: if WorkflowStatus.Outputs is
// removed or renamed, this won't build.
func TestWorkflowStatus_OutputsField_CompileGuard(t *testing.T) {
	var s deploycontracts.WorkflowStatus
	s.Outputs = map[string]map[string]string{
		"sign-image-api": {"signature": "x"},
	}
	if s.Outputs["sign-image-api"]["signature"] != "x" {
		t.Fatal("compile guard inconsistent")
	}
}

// TestExtractStuckPodReason — Red Team loop-console#133 unit coverage.
// Locks the truth table of the pod-stuck detector so a future refactor
// cannot silently regress the ImagePullBackOff / ErrImagePull / CreateContainerError
// signals that gate the reaper's M-03 override.
func TestExtractStuckPodReason(t *testing.T) {
	tests := []struct {
		name   string
		status *forgemodel.WorkflowStatusDetail
		want   string
	}{
		{
			name:   "nil status returns empty",
			status: nil,
			want:   "",
		},
		{
			name: "no nodes returns empty",
			status: &forgemodel.WorkflowStatusDetail{
				Phase: "Running",
			},
			want: "",
		},
		{
			name: "pod node with ImagePullBackOff message returns the message",
			status: &forgemodel.WorkflowStatusDetail{
				Phase: "Running",
				Nodes: map[string]forgemodel.NodeStatus{
					"n1": {Type: "Pod", Message: "ImagePullBackOff: Back-off pulling image \"registry.digitalocean.com/loop-runtime-system/loop-runtime-cosign-signer:v0.1.0\""},
				},
			},
			want: "ImagePullBackOff: Back-off pulling image \"registry.digitalocean.com/loop-runtime-system/loop-runtime-cosign-signer:v0.1.0\"",
		},
		{
			name: "pod node with ErrImagePull returns the message",
			status: &forgemodel.WorkflowStatusDetail{
				Phase: "Running",
				Nodes: map[string]forgemodel.NodeStatus{
					"n1": {Type: "Pod", Message: "ErrImagePull: rpc error 401"},
				},
			},
			want: "ErrImagePull: rpc error 401",
		},
		{
			name: "pod node with CreateContainerError returns the message",
			status: &forgemodel.WorkflowStatusDetail{
				Phase: "Running",
				Nodes: map[string]forgemodel.NodeStatus{
					"n1": {Type: "Pod", Message: "CreateContainerError: invalid image config"},
				},
			},
			want: "CreateContainerError: invalid image config",
		},
		{
			name: "non-Pod node with stuck signal is IGNORED (avoids duplicate reasons from parent StepGroup / DAG nodes)",
			status: &forgemodel.WorkflowStatusDetail{
				Phase: "Running",
				Nodes: map[string]forgemodel.NodeStatus{
					"n1": {Type: "StepGroup", Message: "ImagePullBackOff: mirror"},
				},
			},
			want: "",
		},
		{
			name: "pod node with a benign progress message returns empty (not a stuck signal)",
			status: &forgemodel.WorkflowStatusDetail{
				Phase: "Running",
				Nodes: map[string]forgemodel.NodeStatus{
					"n1": {Type: "Pod", Message: "Waiting for pod to be scheduled"},
				},
			},
			want: "",
		},
		{
			name: "pod node with empty message returns empty",
			status: &forgemodel.WorkflowStatusDetail{
				Phase: "Running",
				Nodes: map[string]forgemodel.NodeStatus{
					"n1": {Type: "Pod", Message: ""},
				},
			},
			want: "",
		},
		{
			name: "Back-off pulling image (kubelet canonical) is a stuck signal",
			status: &forgemodel.WorkflowStatusDetail{
				Phase: "Running",
				Nodes: map[string]forgemodel.NodeStatus{
					"n1": {Type: "Pod", Message: "Back-off pulling image \"ghcr.io/foo:bar\""},
				},
			},
			want: "Back-off pulling image \"ghcr.io/foo:bar\"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractStuckPodReason(tt.status)
			if got != tt.want {
				t.Errorf("extractStuckPodReason() = %q, want %q", got, tt.want)
			}
		})
	}
}
