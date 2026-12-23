// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// The release of an app records whether its image step exported the build cache.
func TestEnrichRecordsWhetherTheImageStepExportedTheCache(t *testing.T) {
	apps := []deploycontracts.AppRelease{{Name: "api"}, {Name: "web"}}
	status := &deploycontracts.WorkflowStatus{Phase: "Succeeded", Outputs: map[string]map[string]string{
		naming.BuildImageStepName("api"): {argo.CacheExportOutput: argo.CacheExportRequested},
		naming.BuildImageStepName("web"): {argo.CacheExportOutput: argo.CacheExportSkipped},
	}}
	enrichAppReleasesWithAttestation(apps, status)
	if !apps[0].CacheExportRequested || apps[1].CacheExportRequested {
		t.Errorf("api requested %v, web requested %v; want true, false", apps[0].CacheExportRequested, apps[1].CacheExportRequested)
	}
}
