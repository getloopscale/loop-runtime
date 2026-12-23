// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/wiringtest"
)

// The API server's build orchestrator gets every setting it takes from the configuration. The
// orchestrator's KEDAEnabled was never passed, so with KEDA on a deploy of an app saved at
// scale to zero answered SCALE_TO_ZERO_UNAVAILABLE (#1229).
func TestOrchestratorDepsCarryTheConfiguration(t *testing.T) {
	cfg := config.Config{RegistryURL: "registry.test", ArgocdSyncTimeout: 7 * time.Second, KEDAEnabled: true}
	deps := orchestratorDeps(cfg, builds.BuildOrchestratorDeps{})

	wiringtest.RequireScalarsSet(t, deps, nil)
	if deps.RegistryURL != cfg.RegistryURL || deps.ArgocdSyncTimeout != cfg.ArgocdSyncTimeout || deps.KEDAEnabled != cfg.KEDAEnabled {
		t.Errorf("deps = {RegistryURL: %q, ArgocdSyncTimeout: %s, KEDAEnabled: %t}, want the configuration's", deps.RegistryURL, deps.ArgocdSyncTimeout, deps.KEDAEnabled)
	}
}
