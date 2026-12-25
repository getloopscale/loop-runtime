// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"testing"
)

// probeWindow is how long a probe fails before the kubelet acts: failureThreshold periods.
func probeWindow(probe map[string]any) (seconds, timeout int) {
	number := func(key string, fallback int) int {
		if v, ok := probe[key].(int); ok {
			return v
		}
		return fallback
	}
	return number("failureThreshold", 3) * number("periodSeconds", 10), number("timeoutSeconds", 1)
}

// A slow vault is taken out of its Service by readiness and is not restarted. The chart's
// liveness defaults (2 failures 5 seconds apart, 3 second timeout) restarted OpenBao after
// ten seconds of slow answers under host load, five times on 2026-12-20, once in the middle
// of the recovery check of a staging deploy (#1021). Liveness now waits about a minute.
func TestOpenBaoLivenessRestartsOnlyAVaultThatStoppedAnswering(t *testing.T) {
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			rendered := renderThirdPartyRelease(t, "secrets.helmfile.yaml.gotmpl", env, "openbao", slices.Concat(helmfileBuildEnv, outputs)...)
			var container map[string]any
			for _, sts := range renderedObjectsOfKind(t, rendered, "StatefulSet") {
				containers, _ := dig(sts, "spec", "template", "spec", "containers").([]any)
				for _, c := range containers {
					if m, _ := c.(map[string]any); m["name"] == "openbao" {
						container = m
					}
				}
			}
			if container == nil {
				t.Fatal("no StatefulSet runs an openbao container")
			}
			liveness, _ := container["livenessProbe"].(map[string]any)
			readiness, _ := container["readinessProbe"].(map[string]any)
			if liveness == nil || readiness == nil {
				t.Fatalf("liveness %v, readiness %v: both must be set", liveness, readiness)
			}
			window, timeout := probeWindow(liveness)
			if window < 60 || timeout < 5 {
				t.Errorf("liveness restarts OpenBao after %d s of failures with a %d s timeout; want at least 60 s and 5 s", window, timeout)
			}
			if ready, _ := probeWindow(readiness); ready >= window {
				t.Errorf("readiness acts after %d s and liveness after %d s: a slow vault must leave the Service before it is restarted", ready, window)
			}
		})
	}
}
