// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"errors"
	"strings"
	"testing"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// The operator's snapshot refuses an app whose autoscaling floor is 0, server or worker: an
// operator cell does not serve an app at zero yet (#2027), and a route to the interceptor
// would lead to a proxy the cell does not run. The refusal is the code the build submit
// answers, and its message names the app, the field and its value, and what to set instead.
// Every other modality still renders.
func TestTheOperatorSnapshotRefusesAnAppThatScalesToZero(t *testing.T) {
	inputs := snapshotInputs()
	worker := inputs["worker-autoscaled"]
	worker.Apps = append([]AppManifestInput(nil), worker.Apps...)
	worker.Apps[0].Autoscaling = &AutoscalingConfig{MinReplicas: 0, MaxReplicas: 4, TargetCPU: 70}
	refused := map[string]struct {
		in  RenderInput
		app string
	}{
		"direct-scale-to-zero": {inputs["direct-scale-to-zero"], "api"},
		"canary-scale-to-zero": {inputs["canary-scale-to-zero"], "api"},
		"canary-mixed":         {inputs["canary-mixed"], "web"},
		"worker at zero":       {worker, "jobs"},
	}
	for name, c := range refused {
		t.Run(name, func(t *testing.T) {
			_, err := RenderSnapshot(c.in)
			var lre *loopruntimeerrors.LoopRuntimeError
			if !errors.As(err, &lre) || lre.Code != ScaleToZeroUnavailableCode {
				t.Fatalf("RenderSnapshot = %v, want %s", err, ScaleToZeroUnavailableCode)
			}
			for _, want := range []string{"App '" + c.app + "'", "min_replicas 0", "#2027", "Set min_replicas to 1 or more"} {
				if !strings.Contains(lre.Message, want) {
					t.Errorf("message %q does not say %q", lre.Message, want)
				}
			}
		})
	}
	for _, name := range []string{"direct-manual", "direct-autoscaled", "canary-manual", "canary-autoscaled", "worker-autoscaled", "direct-paused"} {
		if _, err := RenderSnapshot(inputs[name]); err != nil {
			t.Errorf("%s: RenderSnapshot = %v, want rendered", name, err)
		}
	}
}
