// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// The rollback of an environment registered for delivery, against a real PostgreSQL, through
// the rollback orchestrator the HTTP handler calls. The rollback is a new revision of the
// environment through the outbox, with the target's render; the end of its operation moves the
// releases (migration 000123). The target is a release that was ACTIVE: by ID, a SUPERSEDED
// one; as "the previous release", the one that was ACTIVE last before the one that is now.

// releaseRenders stands in for scaling.ReleaseScaler: the render input of each release is
// the one its build rendered with, and a release it does not know fails, as the scaler fails
// for a build it cannot read.
type releaseRenders map[string]manifests.RenderInput

func (r releaseRenders) ReleaseRenderInput(_ context.Context, rel *db.Release) (manifests.RenderInput, error) {
	in, ok := r[rel.ID]
	if !ok {
		return manifests.RenderInput{}, fmt.Errorf("releaseRenders: no render input for release %s", rel.ID)
	}
	return in, nil
}

type rollbackFixture struct {
	deployFixture
	env      ports.DeliveryEnvironment
	project  string
	renders  releaseRenders
	orch     *release.RollbackOrchestrator
	rollback *release.OperatorRollback
	revision int64
}

const rollbackEnvironment = "production"

func newRollbackFixture(t *testing.T, pool string) *rollbackFixture {
	t.Helper()
	d := newDeployFixture(t, pool)
	renders := releaseRenders{}
	rollback := release.NewOperatorRollback(release.OperatorRollbackDeps{
		Reader:   d.pool,
		Outbox:   &store.PostgresDeliveryOutbox{DB: d.pool},
		Pool:     d.pool.Pool,
		Releases: store.NewReleaseStoreSqlc(d.pool),
		Render:   renders,
		Log:      store.NewRollbackStoreSqlc(d.pool),
	})
	orch := release.NewRollbackOrchestrator(release.RollbackOrchestratorDeps{
		Releases: store.NewReleaseStoreSqlc(d.pool),
		Operator: rollback,
		Delivery: d.router,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	f := &rollbackFixture{deployFixture: d, project: "shop", renders: renders, orch: orch, rollback: rollback}
	build, _ := d.completedBuild(t, f.project, rollbackEnvironment)
	f.env = d.registered(t, build)
	return f
}

// deployed deploys a build of version through the outbox and ends its operation with
// transition, as the cell and the decision worker end it, and returns the build's release.
func (f *rollbackFixture) deployed(t *testing.T, version string, transition ports.DeliveryTransition) string {
	t.Helper()
	build, result := f.completedBuild(t, f.project, rollbackEnvironment)
	render := renderOf(t, result)
	render.Apps = append([]manifests.AppManifestInput(nil), render.Apps...)
	render.Apps[0].ImageRef = "registry.example/web:" + version
	result.Snapshot = manifests.SnapshotOf{Input: render}
	answer, err := f.deploy.Deploy(asTenant(doutTenant), build, result)
	if err != nil {
		t.Fatalf("deploy %s: %v", version, err)
	}
	f.renders[answer.ReleaseID] = render
	f.ended(t, answer.OperationID, transition)
	return answer.ReleaseID
}

// ended has the cell acknowledge the operation's revision and ends the operation with
// transition.
func (f *rollbackFixture) ended(t *testing.T, operationID string, transition ports.DeliveryTransition) {
	t.Helper()
	f.revision++
	f.acknowledged(t, f.env, fmt.Sprintf("uid-%d", f.revision))
	fin := finishing{env: f.env, operation: operationID, transition: transition}
	switch transition {
	case ports.DeliveryTransitionFailed:
		fin.reasonCode = events.FailureProgressDeadline
	case ports.DeliveryTransitionCancelled:
		fin.reasonCode = events.FailureCancelledByUser
	}
	f.finish(t, fin)
}

func (f *rollbackFixture) rollbackTo(to string) release.RollbackRequest {
	return release.RollbackRequest{
		TenantID: doutTenant, ProjectID: f.project, ProjectRef: "prj-" + f.project, ProjectName: f.project,
		Environment: rollbackEnvironment, ToReleaseID: to, CorrelationID: "corr-rollback", UserID: doutOwner,
	}
}

func (f *rollbackFixture) status(t *testing.T, releaseID string) string {
	t.Helper()
	var status string
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM releases WHERE id = $1`, releaseID).Scan(&status); err != nil {
		t.Fatalf("release %s: %v", releaseID, err)
	}
	return status
}

func (f *rollbackFixture) wantStatuses(t *testing.T, want map[string]string) {
	t.Helper()
	for id, status := range want {
		if got := f.status(t, id); got != status {
			t.Fatalf("release %s is %s, want %s", id, got, status)
		}
	}
}

// rollbackOperation is the only rollback operation of the environment.
func (f *rollbackFixture) rollbackOperation(t *testing.T) (operationID, state, releaseID string, revision *int64) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT operation_id::text, state, release_id, revision FROM delivery_operations
		WHERE environment_uid = $1 AND operation_kind = 'rollback'`, f.env.UID).Scan(&operationID, &state, &releaseID, &revision); err != nil {
		t.Fatalf("the rollback operation of %s: %v", f.env.UID, err)
	}
	return operationID, state, releaseID, revision
}

func (f *rollbackFixture) record(t *testing.T, id string) (status, from, to, operationID string) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT status, from_release_id, to_release_id, COALESCE(operation_id::text, '')
		FROM rollbacks WHERE id = $1`, id).Scan(&status, &from, &to, &operationID); err != nil {
		t.Fatalf("rollback record %s: %v", id, err)
	}
	return status, from, to, operationID
}

func (f *rollbackFixture) counts(t *testing.T) (operations, revisions, records int) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM delivery_operations WHERE environment_uid = $1),
		(SELECT count(*) FROM delivery_revisions WHERE environment_uid = $1),
		(SELECT count(*) FROM rollbacks WHERE tenant_id = $2)`, f.env.UID, doutTenant).Scan(&operations, &revisions, &records); err != nil {
		t.Fatal(err)
	}
	return operations, revisions, records
}

// v1 and v2 were ACTIVE in turn and v3 failed. A rollback to v1 by its ID and a rollback to
// the previous release both bring v1 back, past v3, which never ran: a new revision, the
// fourth, with v1's render, recorded through the outbox and never through GitOps. v2 stays
// ACTIVE until the rollback's operation succeeds, and then v1 is ACTIVE and v2 SUPERSEDED.
func TestOperatorRollbackBringsBackTheLastActiveReleaseAndSkipsAFailedOne(t *testing.T) {
	for _, c := range []struct{ name, to string }{{"by its ID", "v1"}, {"to the previous release", ""}} {
		t.Run(c.name, func(t *testing.T) {
			f := newRollbackFixture(t, "request")
			v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
			v2 := f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
			v3 := f.deployed(t, "v3", ports.DeliveryTransitionFailed)
			f.wantStatuses(t, map[string]string{v1: "SUPERSEDED", v2: "ACTIVE", v3: "SYNC_FAILED"})
			to := ""
			if c.to != "" {
				to = v1
			}

			result, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(to))
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			if result.ReactivatedRelease.ID != v1 || result.RolledBackRelease.ID != v2 {
				t.Fatalf("rollback from %s to %s, want from %s (v2) to %s (v1)",
					result.RolledBackRelease.ID, result.ReactivatedRelease.ID, v2, v1)
			}
			if got := f.gitOps.builds(); len(got) != 0 {
				t.Fatalf("builds sent to GitOps = %v, want none", got)
			}
			op, state, target, revision := f.rollbackOperation(t)
			if state != "in_flight" || target != v1 || revision == nil || *revision != 4 {
				t.Fatalf("rollback operation = %s on %s at revision %v, want in_flight on %s (v1) at revision 4", state, target, revision, v1)
			}
			want, err := manifests.RenderSnapshot(f.renders[v1])
			if err != nil {
				t.Fatal(err)
			}
			if got := f.revisionSnapshotDigest(t, f.env, 4); got != store.SnapshotDigest(want) {
				t.Fatalf("revision 4 holds snapshot %s, want v1's render %s", got, store.SnapshotDigest(want))
			}
			if got := f.revisionSnapshotDigest(t, f.env, 2); got == store.SnapshotDigest(want) {
				t.Fatalf("v2's revision holds v1's snapshot: the renders do not tell the versions apart")
			}
			status, from, recordTo, recordOp := f.record(t, result.RollbackID)
			if status != "IN_PROGRESS" || from != v2 || recordTo != v1 || recordOp != op {
				t.Fatalf("rollback record = %s from %s to %s by %s, want IN_PROGRESS from %s to %s by %s", status, from, recordTo, recordOp, v2, v1, op)
			}
			f.wantStatuses(t, map[string]string{v1: "SUPERSEDED", v2: "ACTIVE", v3: "SYNC_FAILED"})

			f.ended(t, op, ports.DeliveryTransitionSucceeded)
			f.wantStatuses(t, map[string]string{v1: "ACTIVE", v2: "SUPERSEDED", v3: "SYNC_FAILED"})
			if status, _, _, _ := f.record(t, result.RollbackID); status != "SUCCEEDED" {
				t.Fatalf("rollback record = %s after the operation succeeded, want SUCCEEDED", status)
			}
		})
	}
}

// The rollback runs on both pools that serve it: the API's request pool and the background
// pool, whose role runs an outbox function only as the first write of its transaction.
func TestOperatorRollbackRunsOnEitherPool(t *testing.T) {
	for _, pool := range deployPools {
		t.Run(pool, func(t *testing.T) {
			f := newRollbackFixture(t, pool)
			v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
			v2 := f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
			result, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(""))
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			if result.ReactivatedRelease.ID != v1 {
				t.Fatalf("rollback to %s, want %s", result.ReactivatedRelease.ID, v1)
			}
			op, _, _, _ := f.rollbackOperation(t)
			f.ended(t, op, ports.DeliveryTransitionSucceeded)
			f.wantStatuses(t, map[string]string{v1: "ACTIVE", v2: "SUPERSEDED"})
		})
	}
}

// The previous release is the one that was ACTIVE last, not the one created last: v1, v2 and
// v3 ACTIVE in turn, a rollback to v1, then v4 deployed. The previous release of v4 is v1,
// although v3 and v2 were created after it.
func TestOperatorRollbackToThePreviousReleaseFollowsActivationNotCreation(t *testing.T) {
	f := newRollbackFixture(t, "request")
	v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
	f.deployed(t, "v3", ports.DeliveryTransitionSucceeded)
	if _, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(v1)); err != nil {
		t.Fatalf("rollback to v1: %v", err)
	}
	op, _, _, _ := f.rollbackOperation(t)
	f.ended(t, op, ports.DeliveryTransitionSucceeded)
	v4 := f.deployed(t, "v4", ports.DeliveryTransitionSucceeded)
	f.wantStatuses(t, map[string]string{v1: "SUPERSEDED", v4: "ACTIVE"})

	result, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(""))
	if err != nil {
		t.Fatalf("rollback to the previous release: %v", err)
	}
	if result.ReactivatedRelease.ID != v1 {
		t.Fatalf("the previous release of v4 is %s, want v1 (%s), the release ACTIVE last before it", result.ReactivatedRelease.ID, v1)
	}
}

// A rollback whose operation fails moves no release: the release rolled back from stays
// ACTIVE, and the target stays SUPERSEDED, a target still. The record closes FAILED.
func TestOperatorRollbackThatFailsLeavesTheActiveRelease(t *testing.T) {
	f := newRollbackFixture(t, "request")
	v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	v2 := f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
	result, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(""))
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	op, _, _, _ := f.rollbackOperation(t)
	f.ended(t, op, ports.DeliveryTransitionFailed)
	f.wantStatuses(t, map[string]string{v1: "SUPERSEDED", v2: "ACTIVE"})
	if status, _, _, _ := f.record(t, result.RollbackID); status != "FAILED" {
		t.Fatalf("rollback record = %s, want FAILED", status)
	}
	again, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(""))
	if err != nil || again.ReactivatedRelease.ID != v1 {
		t.Fatalf("a second rollback = %+v, %v; want v1 (%s) again", again, err, v1)
	}
}

// A rollback asked for while a deploy runs waits for its turn, as any operation does, with no
// revision yet, and the releases stay as they are.
func TestOperatorRollbackAskedWhileADeployRunsWaits(t *testing.T) {
	f := newRollbackFixture(t, "request")
	v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	v2 := f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
	build, result := f.completedBuild(t, f.project, rollbackEnvironment)
	if _, err := f.deploy.Deploy(asTenant(doutTenant), build, result); err != nil {
		t.Fatalf("deploy v3: %v", err)
	}
	answer, err := f.rollback.Rollback(asTenant(doutTenant), f.rollbackTo(""))
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if answer.Outcome != ports.DeliveryRequestPending || answer.Revision != 0 || answer.Target.ID != v1 {
		t.Fatalf("rollback = %s at revision %d to %s, want pending with no revision, to v1 (%s)", answer.Outcome, answer.Revision, answer.Target.ID, v1)
	}
	f.wantStatuses(t, map[string]string{v1: "SUPERSEDED", v2: "ACTIVE"})
}

// A rollback to a release that never ran, to the release ACTIVE now, to a release of another
// environment, or with nothing to go back to, is refused before anything is written: no
// operation, no revision, no record of a rollback.
func TestOperatorRollbackRefusesATargetThatWasNeverActive(t *testing.T) {
	f := newRollbackFixture(t, "request")
	v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)

	t.Run("no previous release", func(t *testing.T) {
		wantRefused(t, f, "", loopruntimeerrors.ErrNoPreviousRelease)
	})
	t.Run("the ACTIVE release", func(t *testing.T) {
		wantRefused(t, f, v1, loopruntimeerrors.ErrInvalidTransition)
	})
	f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
	failed := f.deployed(t, "v3", ports.DeliveryTransitionFailed)
	t.Run("a SYNC_FAILED release", func(t *testing.T) {
		wantRefused(t, f, failed, loopruntimeerrors.ErrInvalidTransition)
	})
	cancelled := f.deployed(t, "v4", ports.DeliveryTransitionCancelled)
	t.Run("a CANCELLED release", func(t *testing.T) {
		if got := f.status(t, cancelled); got != "CANCELLED" {
			t.Fatalf("v4 is %s, want CANCELLED", got)
		}
		wantRefused(t, f, cancelled, loopruntimeerrors.ErrInvalidTransition)
	})
	t.Run("a release of another environment", func(t *testing.T) {
		other, _ := f.completedBuild(t, f.project, "staging")
		otherRelease := &db.Release{BuildID: other.ID, TenantID: doutTenant, ProjectID: f.project, Environment: "staging",
			CreatedBy: doutOwner, CorrelationID: other.CorrelationID}
		if err := store.NewReleaseStoreSqlc(f.request).Create(asTenant(doutTenant), f.request, otherRelease); err != nil {
			t.Fatalf("record a release of another environment: %v", err)
		}
		if _, err := f.admin.Exec(context.Background(), `UPDATE releases SET status = 'SUPERSEDED' WHERE id = $1`, otherRelease.ID); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, f, otherRelease.ID, loopruntimeerrors.ErrReleaseNotFound)
	})
	t.Run("an environment with no ACTIVE release", func(t *testing.T) {
		if _, err := f.admin.Exec(context.Background(), `UPDATE releases SET status = 'SUPERSEDED' WHERE status = 'ACTIVE' AND tenant_id = $1`, doutTenant); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, f, v1, loopruntimeerrors.ErrNoActiveRelease)
	})
}

func wantRefused(t *testing.T, f *rollbackFixture, to string, want *loopruntimeerrors.LoopRuntimeError) {
	t.Helper()
	operations, revisions, records := f.counts(t)
	_, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(to))
	if !errors.Is(err, want) {
		t.Fatalf("rollback to %q = %v, want %s", to, err, want.Code)
	}
	if o, r, n := f.counts(t); o != operations || r != revisions || n != records {
		t.Fatalf("a refused rollback wrote: operations %d -> %d, revisions %d -> %d, records %d -> %d",
			operations, o, revisions, r, records, n)
	}
}

// A rollback that failed never made its target ACTIVE: v1, v2 and v3 ACTIVE in turn, a
// rollback to v1 that fails, and the previous release of v3 is still v2.
func TestOperatorRollbackToThePreviousReleaseSkipsARollbackThatFailed(t *testing.T) {
	f := newRollbackFixture(t, "request")
	v1 := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	v2 := f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
	f.deployed(t, "v3", ports.DeliveryTransitionSucceeded)
	if _, err := f.orch.Rollback(asTenant(doutTenant), f.rollbackTo(v1)); err != nil {
		t.Fatalf("rollback to v1: %v", err)
	}
	op, _, _, _ := f.rollbackOperation(t)
	f.ended(t, op, ports.DeliveryTransitionFailed)

	result, err := f.rollback.Rollback(asTenant(doutTenant), f.rollbackTo(""))
	if err != nil {
		t.Fatalf("rollback to the previous release: %v", err)
	}
	if result.Target.ID != v2 {
		t.Fatalf("the previous release of v3 is %s, want v2 (%s): the rollback to v1 failed", result.Target.ID, v2)
	}
}
