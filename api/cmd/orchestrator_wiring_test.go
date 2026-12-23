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
	cfg := config.Config{RegistryURL: "registry.test", ArgocdSyncTimeout: 7 * time.Second, KEDAEnabled: true, ProgressiveDelivery: true}
	wiringtest.RequireScalarsSet(t, orchestratorDeps(cfg, builds.BuildOrchestratorDeps{}), nil)

	// Each setting follows the configuration both ways: a constant would pass the check above.
	for _, cfg := range []config.Config{
		cfg,
		{RegistryURL: "other.test", ArgocdSyncTimeout: 9 * time.Second, KEDAEnabled: false, ProgressiveDelivery: false},
	} {
		deps := orchestratorDeps(cfg, builds.BuildOrchestratorDeps{})
		if deps.RegistryURL != cfg.RegistryURL || deps.ArgocdSyncTimeout != cfg.ArgocdSyncTimeout || deps.KEDAEnabled != cfg.KEDAEnabled ||
			deps.ProgressiveDelivery != cfg.ProgressiveDelivery {
			t.Errorf("deps = {RegistryURL: %q, ArgocdSyncTimeout: %s, KEDAEnabled: %t, ProgressiveDelivery: %t}, want the configuration's %+v",
				deps.RegistryURL, deps.ArgocdSyncTimeout, deps.KEDAEnabled, deps.ProgressiveDelivery, cfg)
		}
	}
}
