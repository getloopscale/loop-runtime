// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// A deploy the progress deadline failed tells its build's event stream, in the decision's
// transaction, as an activation does with deploy.live and deploy.completed (#1630): one
// deploy.failed with reason_code PROGRESS_DEADLINE_EXCEEDED and the component that held it
// back. The build's deploy error, which GET /api/v1/builds/{id} shows, reads that event; a
// call within the deadline and a call after the failure write nothing.
func TestAProgressDeadlineFailureReachesTheBuildsStream(t *testing.T) {
	f := newDecisionFixture(t)
	env, op, rev := f.newDeployed(t, "dl-stream", "web")
	releaseID, buildID := f.releaseOfOperation(t, op)
	s := uuid.NewString()
	f.progressing(t, env, rev, s, 1)
	f.elapse(t, env.CellID, progressBudget-5*time.Second)
	f.progressing(t, env, rev, s, 2)
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionWithinDeadline {
		t.Fatalf("progress deadline before the budget = %+v, want within_deadline", d)
	}
	if got := f.buildEvents(t, buildID); len(got) != 0 {
		t.Fatalf("events within the deadline = %v, want none", eventTypes(got))
	}

	f.elapse(t, env.CellID, 5*time.Second)
	f.progressing(t, env, rev, s, 3)
	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionFailed {
		t.Fatalf("progress deadline at the budget = %+v, want failed", d)
	}
	got := f.buildEvents(t, buildID)
	if types := eventTypes(got); len(types) != 1 || types[0] != "deploy.failed" {
		t.Fatalf("events after the failure = %v, want one deploy.failed", types)
	}
	data := got[0].Data
	deployID := "d-" + strings.TrimPrefix(releaseID, "rel-")[:8]
	if data["deploy_id"] != deployID || data["release_id"] != releaseID || data["status"] != "failed" ||
		data["reason_code"] != string(events.FailureProgressDeadline) {
		t.Fatalf("deploy.failed = %v, want deploy %s of release %s failed with %s", data, deployID, releaseID, events.FailureProgressDeadline)
	}
	if reason, _ := data["reason"].(string); !strings.Contains(reason, "component web is Progressing") {
		t.Fatalf("deploy.failed reason %q does not name the component that held the deploy back", reason)
	}

	adapter := &db.PgxAdapter{Pool: f.admin}
	failure, err := store.NewPostgresEventStore(adapter, adapter).DeployFailure(context.Background(), buildID)
	if err != nil {
		t.Fatal(err)
	}
	if failure.Code != string(events.FailureProgressDeadline) || !strings.Contains(failure.Reason, "component web") {
		t.Fatalf("deploy error of build %s = %+v, want %s naming component web", buildID, failure, events.FailureProgressDeadline)
	}

	if d := f.fail(t, env, op); d.Outcome != ports.DeliveryDecisionStale {
		t.Fatalf("progress deadline after the failure = %+v, want stale", d)
	}
	if got := f.buildEvents(t, buildID); len(got) != 1 {
		t.Fatalf("events after a second call = %v, want the one deploy.failed", eventTypes(got))
	}
}
