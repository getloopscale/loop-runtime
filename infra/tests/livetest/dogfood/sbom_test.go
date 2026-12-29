// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"testing"
)

func TestSBOMOfAppFindsTheApp(t *testing.T) {
	sboms := []AppSBOM{{AppName: "api", Status: "ready"}, {AppName: "worker", Status: "pending"}}
	if got, ok := SBOMOfApp(sboms, "worker"); !ok || got.Status != "pending" {
		t.Errorf("SBOMOfApp(worker) = %+v, %v", got, ok)
	}
	if _, ok := SBOMOfApp(sboms, "ghost"); ok {
		t.Error("SBOMOfApp found an app the build does not have")
	}
}

// A download path that is not the builds API's is refused before any request: the engine
// sends its token with every request.
func TestDownloadSBOMRefusesAPathOutsideTheBuildsAPI(t *testing.T) {
	e := &Engine{base: "http://127.0.0.1:1/engine"}
	if _, err := e.DownloadSBOM(context.Background(), "https://elsewhere.test/x"); err == nil {
		t.Error("DownloadSBOM accepted a path outside the builds API")
	}
}
