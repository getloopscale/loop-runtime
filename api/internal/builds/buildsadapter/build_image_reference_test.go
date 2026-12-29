// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildsadapter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

type fakeAppImages struct {
	tenant, build string
	images        []store.AppAttestationInfo
	err           error
}

func (f *fakeAppImages) GetBuildAppAttestations(_ context.Context, tenantID, buildID string) ([]store.AppAttestationInfo, error) {
	f.tenant, f.build = tenantID, buildID
	return f.images, f.err
}

// A build says which image each app runs: the repository of the build's project and the
// digest its release recorded. A client and the console read where the image came from;
// an app with no recorded digest yet has no image.
func TestGetBuildStatus_NamesTheImageOfEachApp(t *testing.T) {
	images := &fakeAppImages{images: []store.AppAttestationInfo{{AppName: "api", ImageDigest: "sha256:aa"}}}
	a := &BuildOrchestratorAdapter{
		BuildStore: &fakeBuildStore{
			build: &db.Build{ID: "b-1", TenantID: "tn-1", ProjectID: "shop", ProjectRef: "proj-0a1b2c3d", Status: "SUCCEEDED", CreatedAt: time.Now()},
			apps:  []db.BuildAppSpec{{Name: "api", Type: "server"}, {Name: "worker", Type: "worker"}},
		},
		AppImages:   images,
		RegistryURL: "123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-tenants",
	}

	resp, err := a.GetBuildStatus(context.Background(), "b-1")
	if err != nil {
		t.Fatal(err)
	}
	if images.tenant != "tn-1" || images.build != "b-1" {
		t.Errorf("read the images of tenant %q build %q", images.tenant, images.build)
	}
	if got, want := resp.Apps[0].Image, "123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-tenants/tn-1/proj-0a1b2c3d/api@sha256:aa"; got != want {
		t.Errorf("api image = %q, want %q", got, want)
	}
	if resp.Apps[1].Image != "" {
		t.Errorf("worker image = %q, want none: no digest was recorded", resp.Apps[1].Image)
	}
}

// A failed read of the images is an error, not a build that names no image.
func TestGetBuildStatus_FailsWhenTheImagesCannotBeRead(t *testing.T) {
	a := &BuildOrchestratorAdapter{
		BuildStore: &fakeBuildStore{
			build: &db.Build{ID: "b-1", TenantID: "tn-1", ProjectRef: "proj-0a1b2c3d", CreatedAt: time.Now()},
			apps:  []db.BuildAppSpec{{Name: "api"}},
		},
		AppImages:   &fakeAppImages{err: errors.New("connection refused")},
		RegistryURL: "registry.test/loop-runtime-tenants",
	}
	if _, err := a.GetBuildStatus(context.Background(), "b-1"); err == nil {
		t.Fatal("an unread image list answered a build")
	}
}
