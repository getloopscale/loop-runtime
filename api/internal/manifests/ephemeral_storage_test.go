// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// podSpecs returns the pod spec of every Deployment and Rollout in rendered output, as
// generic maps, so the assertions read the YAML the cluster receives.
func podSpecs(t *testing.T, rendered string) []map[string]any {
	t.Helper()
	var specs []map[string]any
	for _, doc := range strings.Split(rendered, "\n---\n") {
		var obj map[string]any
		if err := sigsyaml.Unmarshal([]byte(doc), &obj); err != nil || obj == nil {
			continue
		}
		if obj["kind"] != "Deployment" && obj["kind"] != "Rollout" {
			continue
		}
		spec, _ := obj["spec"].(map[string]any)
		template, _ := spec["template"].(map[string]any)
		podSpec, _ := template["spec"].(map[string]any)
		if podSpec == nil {
			t.Fatalf("%s without a pod spec", obj["kind"])
		}
		specs = append(specs, podSpec)
	}
	if len(specs) == 0 {
		t.Fatal("no Deployment or Rollout rendered")
	}
	return specs
}

func dig(m map[string]any, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		next, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = next[k]
	}
	return cur
}

// An app that writes without end to /tmp fills the node's disk and makes the kubelet evict
// its neighbours. The scratch volume has a size limit, and the container declares its
// ephemeral storage, so the kubelet evicts that pod alone, and the namespace quota counts it.
func TestRender_AppScratchSpaceAndEphemeralStorageAreBounded(t *testing.T) {
	for _, progressive := range []bool{false, true} {
		input := baseInput()
		input.ProgressiveDelivery = progressive
		input.Apps = []AppManifestInput{{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"}}

		for _, podSpec := range podSpecs(t, mustRender(t, input)) {
			var tmpLimit any
			volumes, _ := podSpec["volumes"].([]any)
			for _, v := range volumes {
				vol, _ := v.(map[string]any)
				if vol["name"] == "tmp" {
					tmpLimit = dig(vol, "emptyDir", "sizeLimit")
				}
			}
			if tmpLimit != AppTmpSizeLimit {
				t.Errorf("progressive=%v: /tmp emptyDir sizeLimit = %v, want %s", progressive, tmpLimit, AppTmpSizeLimit)
			}

			containers, _ := podSpec["containers"].([]any)
			if len(containers) == 0 {
				t.Fatalf("progressive=%v: no container", progressive)
			}
			c, _ := containers[0].(map[string]any)
			if got := dig(c, "resources", "requests", "ephemeral-storage"); got != AppEphemeralStorageRequest {
				t.Errorf("progressive=%v: requests.ephemeral-storage = %v, want %s", progressive, got, AppEphemeralStorageRequest)
			}
			if got := dig(c, "resources", "limits", "ephemeral-storage"); got != AppEphemeralStorageLimit {
				t.Errorf("progressive=%v: limits.ephemeral-storage = %v, want %s", progressive, got, AppEphemeralStorageLimit)
			}
		}
	}
}
