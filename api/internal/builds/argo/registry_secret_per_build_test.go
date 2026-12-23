// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// Every step that reaches the registry (image, signature, SBOM) mounts the build's own
// registry Secret, which holds its tenant's credential, and none mounts the Secret every
// build shared.
func TestEveryRegistryStepMountsTheBuildsOwnSecret(t *testing.T) {
	for _, keyless := range []bool{false, true} {
		params := testInfraParams()
		params.CosignKeyless = keyless
		params.Env = "staging"
		wf, err := NewWorkflowBuilder(params).Build(testSpec())
		if err != nil {
			t.Fatal(err)
		}
		dict, err := wf.ToDict()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(dict)
		rendered := string(raw)
		own := `"secretName":"` + naming.RegistrySecretName("build-001") + `"`
		if strings.Contains(rendered, `"secretName":"buildkit-registry-config"`) {
			t.Errorf("keyless=%v: a step mounts the registry Secret every build shared", keyless)
		}
		// One pod-level volume, which buildkit, cosign and syft mount by name.
		if got := strings.Count(rendered, own); got != 1 {
			t.Errorf("keyless=%v: %d volumes of %s, want the one the registry steps mount", keyless, got, own)
		}
	}
}

func TestRegistrySecretNameIsPerBuild(t *testing.T) {
	if got := naming.RegistrySecretName("build-0123456789abcdef"); got != "buildkit-registry-build-0123456789abcdef" {
		t.Errorf("RegistrySecretName = %q", got)
	}
}
