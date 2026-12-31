// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The removal of an environment's last app through the outbox (migration delivery_remove_app,
// #1999; formal/delivery/ActivationDecision.tla EmptyIntents and PointerFollowsTheTerminal).
// A remove_app carries the ACTIVE release and the empty snapshot rendered from it. It is
// refused while any operation runs or waits, and when what it was rendered from changed. Its
// empty revision is the only one the decision activates, and the activation supersedes the
// release and takes the ACTIVE pointer off the environment target in the same transaction.

// removalOf is the request to remove the last app of env, rendered from release.
func removalOf(env ports.DeliveryEnvironment, operationID, release string) ports.DeliveryOperationRequest {
	in := operationRequest(env, ports.DeliveryOperationRemoveApp, operationID, "remove-"+release)
	in.ReleaseID = release
	in.Snapshot = manifests.EmptySnapshot()
	return in
}

// live seeds env with release ACTIVE and the environment target pointing at it, as a deploy
// that succeeded leaves them, and returns the release.
func (f decisionFixture) live(t *testing.T, env ports.DeliveryEnvironment, content string) string {
	t.Helper()
	release := releaseOf(env, content)
	f.seedRelease(t, env, release, "ACTIVE")
	ctx := context.Background()
	if _, err := f.admin.Exec(ctx, `INSERT INTO environment_targets (tenant_id, project_id, environment,
		desired_release_id, active_release_id, updated_by, correlation_id) VALUES ($1, $2, $3, $4, $4, $5, 'corr-live')`,
		doutTenant, env.ProjectID, env.Environment, release, doutOwner); err != nil {
		t.Fatalf("environment target of %s: %v", env.Environment, err)
	}
	t.Cleanup(func() {
		if _, err := f.admin.Exec(ctx, `DELETE FROM environment_targets WHERE tenant_id = $1 AND project_id = $2`,
			doutTenant, env.ProjectID); err != nil {
			t.Errorf("cleanup environment_targets: %v", err)
		}
	})
	return release
}

// emptyCertified has the cell acknowledge the environment's revision and report it Ready with
// no component, in a session that is observed, and returns the certification request.
func (f decisionFixture) emptyCertified(t *testing.T, env ports.DeliveryEnvironment) ports.DeliveryCertificationRequest {
	t.Helper()
	f.acknowledged(t, env, "uid-1")
	s := uuid.NewString()
	f.observe(t, "cell-0", s, 1)
	r := f.request(t, env)
	f.statusIn(t, env, "uid-1", s, 1, true)
	return r
}

// The removal of the last app empties the environment: its empty revision activates, the
// operation ends with remove_app.succeeded, the release goes from ACTIVE to SUPERSEDED, and
// the environment target stays with no ACTIVE release, all in the decision's transaction.
func TestTheRemovalOfTheLastAppEmptiesTheEnvironment(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "rma-empty", "cell-0")
	release := f.live(t, env, "live")
	op := uuid.NewString()

	got := f.requestOp(t, removalOf(env, op, release))

	if got.Outcome != ports.DeliveryRequestStarted || got.State != ports.DeliveryOperationInFlight || got.Revision == 0 {
		t.Fatalf("removal answered %+v, want started in flight with its revision", got)
	}
	r := f.emptyCertified(t, env)
	f.wantDecision(t, env, r, ports.DeliveryDecisionActivated)
	f.ended(t, env, op, "succeeded", 1)
	if ev := f.events(t, env, op); ev[0].Type != "remove_app.succeeded" {
		t.Errorf("terminal event %s, want remove_app.succeeded", ev[0].Type)
	}
	if got := f.releaseStatus(t, release); got != "SUPERSEDED" {
		t.Errorf("the removed release is %s, want SUPERSEDED", got)
	}
	if desired, active, found := f.target(t, env); !found || active != "" {
		t.Errorf("environment target found %v with ACTIVE release %q (desired %q), want it kept with none", found, active, desired)
	}
	if rev := f.activeRevision(t, env); rev == nil || *rev != got.Revision {
		t.Errorf("active revision %v, want the removal's %d", rev, got.Revision)
	}
	// A change of configuration renders the release the environment serves: none now. The
	// function runs as the schema's owner, under the tenant's scope as its callers set it.
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
		t.Fatal(err)
	}
	var served *string
	if err := tx.QueryRow(ctx, `SELECT delivery_served_release($1)`, env.UID).Scan(&served); err != nil {
		t.Fatal(err)
	}
	if served != nil {
		t.Errorf("the environment serves release %s after its last app was removed, want none", *served)
	}
}

// An empty revision of any other kind still activates nothing: only remove_app empties an
// environment (mutant empty-activates-any-kind).
func TestAnEmptyRevisionOfAnotherKindActivatesNothing(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "rma-other", "cell-0")
	in := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "rma-other")
	in.Snapshot = manifests.EmptySnapshot()
	f.beginOp(t, in)
	r := f.emptyCertified(t, env)

	d := f.wantDecision(t, env, r, ports.DeliveryDecisionNotReady)

	if d.Reason != "the revision has no component" {
		t.Errorf("reason %q, want the revision has no component", d.Reason)
	}
}

// A removal is refused while another operation of the environment is in flight, and the
// refusal names that operation and says to ask again once it ends: a removal pending behind a
// deploy would undo the deploy once it started.
func TestARemovalIsRefusedWhileAnotherOperationRuns(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "rma-busy", "cell-0")
	release := f.live(t, env, "live")
	deploy, _ := f.begunKind(t, env, ports.DeliveryOperationDeploy, "next", "")

	_, err := f.tryRequest(t, removalOf(env, uuid.NewString(), release))

	if !errors.Is(err, ports.ErrDeliveryOperationInFlight) {
		t.Fatalf("removal with deploy %s in flight: %v, want ErrDeliveryOperationInFlight", deploy, err)
	}
	if msg := err.Error(); !strings.Contains(msg, deploy) || !strings.Contains(msg, "wait for it to end and ask for the removal again") {
		t.Errorf("refusal %q does not name deploy %s and what to do", msg, deploy)
	}
	if got := f.releaseStatus(t, release); got != "ACTIVE" {
		t.Errorf("the release is %s after a refused removal, want ACTIVE", got)
	}
}

// The same removal asked for again while it runs answers where it stands instead of being
// refused as another operation in flight.
func TestARemovalAskedAgainIsReplayed(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "rma-replay", "cell-0")
	release := f.live(t, env, "live")
	in := removalOf(env, uuid.NewString(), release)
	first := f.requestOp(t, in)

	again, err := f.tryRequest(t, in)

	if err != nil || again.Outcome != ports.DeliveryRequestReplayed || again.Revision != first.Revision {
		t.Fatalf("the same removal again: %+v, %v; want replayed at revision %d", again, err, first.Revision)
	}
}

// A removal rendered from what the environment no longer has is refused: a release that is no
// longer the ACTIVE one, or a configuration that changed since the render.
func TestAStaleRemovalIsRefused(t *testing.T) {
	t.Run("release no longer ACTIVE", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.environment(t, doutTenant, "rma-stale-rel", "cell-0")
		old := releaseOf(env, "old")
		f.seedRelease(t, env, old, "SUPERSEDED")
		f.live(t, env, "live")

		_, err := f.tryRequest(t, removalOf(env, uuid.NewString(), old))

		if !errors.Is(err, ports.ErrDeliveryRemovalStale) {
			t.Fatalf("removal of a SUPERSEDED release: %v, want ErrDeliveryRemovalStale", err)
		}
	})
	t.Run("configuration changed", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.environment(t, doutTenant, "rma-stale-cfg", "cell-0")
		release := f.live(t, env, "live")
		if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET configuration_version = 1
			WHERE environment_uid = $1`, env.UID); err != nil {
			t.Fatal(err)
		}

		_, err := f.tryRequest(t, removalOf(env, uuid.NewString(), release))

		if !errors.Is(err, ports.ErrDeliveryRemovalStale) {
			t.Fatalf("removal rendered at configuration version 0 of an environment at 1: %v, want ErrDeliveryRemovalStale", err)
		}
	})
}

// A remove_app carries the empty revision and nothing else: one whose snapshot holds a
// component is refused for good.
func TestARemovalWithAComponentIsRefused(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "rma-component", "cell-0")
	release := f.live(t, env, "live")
	in := removalOf(env, uuid.NewString(), release)
	in.Snapshot = snapshotOf("rma-component", "web")

	_, err := f.tryRequest(t, in)

	if !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("removal with a component: %v, want ErrDeliveryInvalidRequest", err)
	}
}

// The deletion of the environment and a removal in flight serialize on the environment's row.
// The deletion first ends the removal cancelled ENVIRONMENT_DELETED and moves no release; the
// removal first activates, and the deletion then ends nothing.
func TestARemovalAndTheEnvironmentsDeletionSerialize(t *testing.T) {
	t.Run("deletion first", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.environment(t, doutTenant, "rma-del-first", "cell-0")
		release := f.live(t, env, "live")
		op := uuid.NewString()
		f.requestOp(t, removalOf(env, op, release))
		r := f.emptyCertified(t, env)

		f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "rma-del-first"))

		if state, reason := f.operationState(t, env, op); state != "cancelled" || reason != "ENVIRONMENT_DELETED" {
			t.Fatalf("removal is %s %s after the deletion, want cancelled ENVIRONMENT_DELETED", state, reason)
		}
		if d, err := f.activator.Activate(context.Background(), env.UID, r.ID); err == nil && d.Outcome == ports.DeliveryDecisionActivated {
			t.Fatalf("the removal activated after the deletion: %+v", d)
		}
		if got := f.releaseStatus(t, release); got != "ACTIVE" {
			t.Errorf("the release is %s, want ACTIVE: a cancelled removal moves no release", got)
		}
	})
	t.Run("removal first", func(t *testing.T) {
		f := newDecisionFixture(t)
		env := f.environment(t, doutTenant, "rma-rm-first", "cell-0")
		release := f.live(t, env, "live")
		op := uuid.NewString()
		f.requestOp(t, removalOf(env, op, release))
		f.wantDecision(t, env, f.emptyCertified(t, env), ports.DeliveryDecisionActivated)

		del := f.deleteEnvironment(t, deletionRequest(env, uuid.NewString(), "rma-rm-first"))

		if state, _ := f.operationState(t, env, op); state != "succeeded" {
			t.Fatalf("removal is %s after the deletion that followed it, want succeeded", state)
		}
		if del.OperationID == "" {
			t.Errorf("deletion %+v, want it recorded", del)
		}
		if got := f.releaseStatus(t, release); got != "SUPERSEDED" {
			t.Errorf("the release is %s, want SUPERSEDED by the removal", got)
		}
	})
}
