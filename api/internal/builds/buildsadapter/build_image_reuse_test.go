// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildsadapter

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// A build of a commit an earlier build already built reuses that build's
// signed image: its workflow runs no install or image step for the app, so
// its log has no such phases. The build responses say which apps reused an
// image, so a reader of the log knows why those phases are missing.
func TestGetBuildStatus_MarksTheAppsThatReusedAnImage(t *testing.T) {
	a := &BuildOrchestratorAdapter{BuildStore: &fakeBuildStore{
		build: &db.Build{ID: "b-reuse", Status: "SUCCEEDED", CreatedAt: time.Now()},
		apps: []db.BuildAppSpec{
			{Name: "api", Type: "server", ReusedImage: &db.ReusedImage{Digest: "sha256:aa", Signature: "sig", SignedAt: time.Now()}},
			{Name: "worker", Type: "worker"},
		},
	}}

	resp, err := a.GetBuildStatus(context.Background(), "b-reuse")
	if err != nil {
		t.Fatalf("GetBuildStatus: %v", err)
	}
	want := []buildshttp.BuildAppInfo{
		{Name: "api", Type: "server", ImageReused: true},
		{Name: "worker", Type: "worker"},
	}
	assertApps(t, resp.Apps, want)
}

func TestDecodeAppsSpecForListing_MarksTheAppsThatReusedAnImage(t *testing.T) {
	raw := json.RawMessage(`[
		{"name":"api","type":"server","reused_image":{"digest":"sha256:aa","signature":"sig","signed_at":"2026-12-12T11:20:00Z"}},
		{"name":"worker","type":"worker"}
	]`)

	apps, err := decodeAppsSpecForListing(raw)
	if err != nil {
		t.Fatalf("decodeAppsSpecForListing: %v", err)
	}
	want := []buildshttp.BuildAppInfo{
		{Name: "api", Type: "server", ImageReused: true},
		{Name: "worker", Type: "worker"},
	}
	assertApps(t, apps, want)
}

// The field is left out for an app that built its image, so the response of
// every build that reused nothing keeps its earlier shape.
func TestBuildAppInfo_OmitsImageReusedForABuiltImage(t *testing.T) {
	out, err := json.Marshal([]buildshttp.BuildAppInfo{{Name: "api", Type: "server"}, {Name: "web", ImageReused: true}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(out), `[{"name":"api","type":"server"},{"name":"web","image_reused":true}]`; got != want {
		t.Errorf("JSON = %s, want %s", got, want)
	}
}

func assertApps(t *testing.T, got, want []buildshttp.BuildAppInfo) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("apps = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("app %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}
