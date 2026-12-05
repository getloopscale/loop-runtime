// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// #56: the cells admitted every tenant image without checking its cosign signature. The
// only ClusterImagePolicy matched a registry no image comes from and had a static "pass"
// authority. The tenant policy matches the tenant registry and verifies the signature with
// the public half of the key the build signs with, which the staging deploy copies from
// the build cluster into each cell. It starts in warn: a wrong key would refuse every
// tenant pod.
func TestStagingCell_VerifiesTenantImagesWithTheBuildsKey(t *testing.T) {
	rendered := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "admission-policies",
		"charts/loop-runtime-admission-policies", stagingMonitoringOutputs()...)
	policy := renderedObject(t, rendered, "ClusterImagePolicy", "loop-runtime-tenant-images")
	if policy == nil {
		t.Fatal("the staging cell renders no loop-runtime-tenant-images ClusterImagePolicy")
	}
	var globs []string
	for _, image := range asSlice(dig(policy, "spec", "images")) {
		globs = append(globs, dig(image, "glob").(string))
	}
	if len(globs) != 1 || globs[0] != "172.29.0.1:9597/loop-runtime-tenants/**" {
		t.Errorf("tenant policy globs = %v, want only the tenant registry prefix", globs)
	}
	if got := dig(policy, "spec", "mode"); got != "warn" {
		t.Errorf("tenant policy mode = %v, want warn until a deploy shows it admits signed images", got)
	}
	authorities := asSlice(dig(policy, "spec", "authorities"))
	if len(authorities) != 1 {
		t.Fatalf("tenant policy has %d authorities, want one key authority", len(authorities))
	}
	if dig(authorities[0], "static") != nil {
		t.Error("the tenant policy has a static authority, which admits without a signature")
	}
	if got := dig(authorities[0], "key", "secretRef", "name"); got != "tenant-signing-pubkey" {
		t.Errorf("tenant policy key secretRef = %v, want tenant-signing-pubkey", got)
	}
	if strings.Contains(rendered, "cosign.key") || strings.Contains(rendered, "cosign.password") {
		t.Error("the cell's admission release names the private key")
	}
}
