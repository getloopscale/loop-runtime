// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// A build that reuses an image pushes no tag of its own, so the image reference its
// release records is the reused image by digest, which the registry holds.
func TestAReusedAppRecordsTheImageByDigestNotATagItNeverPushed(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	apps := []deploycontracts.AppRelease{deploycontracts.BuildAppRelease(
		"registry.test:5000/tenants", "tn-1", "shop", "proj-0a1b2c3d", "api", "c1", "build-00000000000000bb",
		"production", "example.com", "server", "container")}
	specs := []db.BuildAppSpec{{Name: "api", ReusedImage: &db.ReusedImage{
		Digest: digest, Signature: "sig", SignedAt: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
	}}}

	applyReusedImages(apps, specs)

	if want := "registry.test:5000/tenants/tn-1/proj-0a1b2c3d/api@" + digest; apps[0].ImageDigest != want {
		t.Errorf("reused image reference = %q, want %q", apps[0].ImageDigest, want)
	}
}

// The image reference of a built app is the one its signing step signed, which names the
// tag the workflow pushed: a workflow the previous API submitted pushed the commit tag,
// and the API that completes it must not record a tag of the current scheme.
func TestABuiltAppRecordsTheReferenceItsSigningStepSigned(t *testing.T) {
	const digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const pushed = "registry.test:5000/tenants/tn-1/proj-0a1b2c3d/api:c1"
	apps := []deploycontracts.AppRelease{deploycontracts.BuildAppRelease(
		"registry.test:5000/tenants", "tn-1", "shop", "proj-0a1b2c3d", "api", "c1", "build-00000000000000aa",
		"production", "example.com", "server", "container")}
	status := &deploycontracts.WorkflowStatus{Outputs: map[string]map[string]string{
		naming.SignStepName("api"): {"signature": pushed + "@" + digest, "digest": digest},
	}}

	enrichAppReleasesWithAttestation(apps, status)

	if apps[0].ImageDigest != pushed {
		t.Errorf("built image reference = %q, want the signed one %q", apps[0].ImageDigest, pushed)
	}
}
