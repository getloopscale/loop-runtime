// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"testing"

	forge "github.com/getloopscale/argo-workflows-go"
)

// Signing and attesting reach the transparency log over the internet. A 502
// from Rekor failed a staging build of a healthy commit (#440), so the steps
// retry like the other steps that reach the network.
func TestCosignStepsRetryATransientFailure(t *testing.T) {
	params := CosignSignParams{AppName: "app", ImageTag: "registry.example.com/org/app:abc"}
	keyless := params
	keyless.Keyless = true

	steps := map[string]*forge.Script{
		"sign with a key":   cosignSignTemplateWithParams(params),
		"sign keyless":      cosignSignTemplateWithParams(keyless),
		"attest with a key": cosignAttestTemplate(CosignAttestParams{AppName: "app", ImageTag: "registry.example.com/org/app:abc", SBOMLocalPath: "/workspace/sbom-app.cdx.json"}),
	}
	for name, step := range steps {
		if step.RetryStrategy == nil || step.RetryStrategy.Limit == nil {
			t.Errorf("%s: no retry strategy", name)
		}
	}
}
