// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"os"
	"strings"
	"testing"
)

// B-022: `loop-console` is the engine's authenticating proxy. `r.Route("/engine")` strips the prefix,
// applies requireJWT and forwards to `loop-runtime-api`; when it goes down, `/engine/*` and `/v1/*` return 502
// TOGETHER, even with the engine healthy — measured on 2026-08-10.
//
// It was the only component with that coupling that NOBODY probed. Without an availability
// series, the B-022 bullet that demands "measured risk, not a drawing on the whiteboard" had no
// way to be answered — and the authentication-boundary decision it conditions stayed stuck.
//
// This test exists so the probe does not disappear silently: a removed target breaks nothing
// visibly, it only erases the data, and the missing data is invisible until someone needs it.
func TestProbeCoversLoopConsole(t *testing.T) {
	const path = "../../helm/monitoring/manifests/probe-targets.yaml"
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("probe-targets missing: %v", err)
	}
	s := string(b)

	if !strings.Contains(s, "loop-console.loop-runtime-system.svc") {
		t.Error("`loop-console` left the probe targets: without it there is no availability " +
			"series for the component whose outage also takes down the engine path (B-022)")
	}
	// The counterpart: the targets that already existed must not have been replaced by the new one.
	for _, target := range []string{
		"loop-runtime-api.loop-runtime-system.svc",
		"gitea-http.loop-runtime-system.svc",
		"traefik.loop-runtime-system.svc",
		"argocd-server.argocd.svc",
	} {
		if !strings.Contains(s, target) {
			t.Errorf("target %q disappeared from the probes", target)
		}
	}
}
