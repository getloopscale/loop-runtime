// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
)

// The release of a deploy through the outbox follows its operation's end: a deploy a newer
// one superseded ends CANCELLED, and a deploy whose operation succeeded is ACTIVE. Left
// READY, GET /builds/{id} reads either deploy as in progress for good, because nothing else
// moves the release.
//
// This test fails until the decision worker moves the release at the operation's end, through
// its redefinition of delivery_record_operation_end (#1657). It ends the operation through
// delivery_finish_operation once the cell acknowledged the revision, as the worker does; that
// function records the end with delivery_record_operation_end.
func TestTheReleaseOfAnOutboxDeployFollowsTheEndOfItsOperation(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, f deployFixture) {
		running, runningResult := f.completedBuild(t, "shop", "ended")
		env := f.registered(t, running)
		if _, err := f.deploy.Deploy(asTenant(doutTenant), running, runningResult); err != nil {
			t.Fatalf("deploy in flight: %v", err)
		}
		older, olderResult := f.completedBuild(t, "shop", "ended")
		if _, err := f.deploy.Deploy(asTenant(doutTenant), older, olderResult); err != nil {
			t.Fatalf("pending deploy: %v", err)
		}
		newer, newerResult := f.completedBuild(t, "shop", "ended")
		if _, err := f.deploy.Deploy(asTenant(doutTenant), newer, newerResult); err != nil {
			t.Fatalf("newer deploy: %v", err)
		}
		if state, _, _ := f.operationOf(t, env, release.DeployOperationID(older.ID)); state != "superseded" {
			t.Fatalf("the older deploy's operation is %s, want superseded", state)
		}
		f.acknowledged(t, env, "uid-ended")
		f.finish(t, finishing{env: env, operation: release.DeployOperationID(running.ID),
			transition: ports.DeliveryTransitionSucceeded})

		for _, want := range []struct {
			build  string
			status string
			reads  string
		}{
			{older.ID, "CANCELLED", "cancelled"},
			{running.ID, "ACTIVE", "succeeded"},
		} {
			_, statuses := f.releasesOf(t, want.build)
			if len(statuses) != 1 || statuses[0] != want.status || buildshttp.DeployStatusOf(statuses[0]) != want.reads {
				t.Errorf("release of %s = %v, want one %s, read as %s", want.build, statuses, want.status, want.reads)
			}
		}
	})
}
