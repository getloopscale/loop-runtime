// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Changes of configuration as delivery operations, and the render of a starting operation
// (migration delivery_configuration_operations; formal/delivery/PendingConfiguration.tla), against a real PostgreSQL.
// The requests go through the request role's store with a renderer wired, the renders
// through the worker pool's store, as the decision worker records them; each test of a rule
// names the model's mutant or invariant it checks.

// wired is the request role's outbox where a renderer is wired.
func (f deliveryOutboxFixture) wired() *store.PostgresDeliveryOutbox {
	return &store.PostgresDeliveryOutbox{DB: f.request, RendersStartingOperations: true}
}

// renders is the worker pool's outbox, as the decision worker renders on it.
func (f deliveryOutboxFixture) renders() *store.PostgresDeliveryOutbox {
	return &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: f.worker}}
}

func (f deliveryOutboxFixture) tryAsk(t *testing.T, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error) {
	t.Helper()
	in = f.withRelease(t, in)
	tx, _ := f.begin(t, doutTenant)
	got, err := f.wired().RequestOperation(asTenant(doutTenant), tx, in)
	if err != nil {
		_ = tx.Tx.Rollback(context.Background())
		return got, err
	}
	return got, tx.Tx.Commit(asTenant(doutTenant))
}

func (f deliveryOutboxFixture) ask(t *testing.T, in ports.DeliveryOperationRequest) ports.DeliveryRequestAnswer {
	t.Helper()
	got, err := f.tryAsk(t, in)
	if err != nil {
		t.Fatalf("request %s %s: %v", in.OperationKind, in.OperationID, err)
	}
	return got
}

// change is a request for a change of configuration of kind with value.
func change(env ports.DeliveryEnvironment, kind ports.DeliveryOperationKind, operationID string, value int) ports.DeliveryOperationRequest {
	rev := deliveryRequest(doutTenant, env, operationID, fmt.Sprintf("%s-%d", kind, value))
	rev.OperationKind, rev.Snapshot = kind, nil
	// Each kind's canonical configuration (ports.CheckOperationConfiguration): a pause and a
	// resume have one each, so value tells them apart only in the request digest.
	var configuration string
	switch kind {
	case ports.DeliveryOperationDomain:
		configuration = fmt.Sprintf(`{"domains":[{"app":"web","host":"shop-%d.example.com","certificate_source":"cert_manager"}]}`, value)
	case ports.DeliveryOperationPause:
		configuration = `{"paused":true}`
	case ports.DeliveryOperationResume:
		configuration = `{"paused":false}`
	default:
		configuration = fmt.Sprintf(`{"app":"web","replicas":%d}`, value)
	}
	return ports.DeliveryOperationRequest{DeliveryRevisionRequest: rev,
		Configuration: json.RawMessage(configuration), CorrelationID: "corr-" + operationID}
}

// configured is a row of delivery_operations with what this migration added.
type configured struct {
	State, ReasonCode      string
	Revision               *int64
	FoldedInto, Superseded *string
	HasSnapshot            bool
	RenderedConfiguration  map[string]string
}

func (f deliveryOutboxFixture) op(t *testing.T, env ports.DeliveryEnvironment, operationID string) configured {
	t.Helper()
	var r configured
	var rendered []byte
	if err := f.admin.QueryRow(context.Background(), `SELECT state, reason_code, revision, folded_into_operation_id::text,
		superseded_by::text, pending_snapshot IS NOT NULL, rendered_configuration
		FROM delivery_operations WHERE environment_uid = $1 AND operation_id = $2`, env.UID, operationID).
		Scan(&r.State, &r.ReasonCode, &r.Revision, &r.FoldedInto, &r.Superseded, &r.HasSnapshot, &rendered); err != nil {
		t.Fatalf("operation %s: %v", operationID, err)
	}
	if rendered != nil {
		if err := json.Unmarshal(rendered, &r.RenderedConfiguration); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (f deliveryOutboxFixture) wantState(t *testing.T, env ports.DeliveryEnvironment, operationID, state string) configured {
	t.Helper()
	got := f.op(t, env, operationID)
	if got.State != state {
		t.Fatalf("operation %s is %s (%+v), want %s", operationID, got.State, got, state)
	}
	return got
}

// renderInput reads what the environment's starting operation renders.
func (f deliveryOutboxFixture) renderInput(t *testing.T, env ports.DeliveryEnvironment) ports.DeliveryRenderInput {
	t.Helper()
	in, ok, err := f.renders().RenderInput(context.Background(), env.UID)
	if err != nil || !ok {
		t.Fatalf("render input of %s: %v, starting %v", env.UID, err, ok)
	}
	return in
}

// failRender fails the render read as in, as the decision worker does.
func (f deliveryOutboxFixture) failRender(t *testing.T, in ports.DeliveryRenderInput, reason string) ports.DeliveryRenderOutcome {
	t.Helper()
	outcome, err := f.renders().FailRender(context.Background(), in, reason)
	if err != nil {
		t.Fatalf("fail the render of %s: %v", in.OperationID, err)
	}
	return outcome
}

// render reads the environment's starting operation and records a render of it, as the
// decision worker does.
func (f deliveryOutboxFixture) render(t *testing.T, env ports.DeliveryEnvironment, content string) (ports.DeliveryRenderInput, ports.DeliveryRenderOutcome, int64) {
	t.Helper()
	in, ok, err := f.renders().RenderInput(context.Background(), env.UID)
	if err != nil || !ok {
		t.Fatalf("render input of %s: %v, starting %v", env.UID, err, ok)
	}
	outcome, revision, err := f.renders().RecordRender(context.Background(), in, snapshotOf("render:"+content))
	if err != nil {
		t.Fatalf("record the render of %s: %v", in.OperationID, err)
	}
	return in, outcome, revision
}

func (f deliveryOutboxFixture) rendered(t *testing.T, env ports.DeliveryEnvironment, content string) int64 {
	t.Helper()
	_, outcome, revision := f.render(t, env, content)
	if outcome != ports.DeliveryRenderRendered {
		t.Fatalf("render %s: %s, want rendered", content, outcome)
	}
	return revision
}

// succeed acknowledges the environment's pending command and ends op as succeeded.
func (f deliveryOutboxFixture) succeed(t *testing.T, env ports.DeliveryEnvironment, op string) {
	t.Helper()
	f.acknowledged(t, env, "uid-"+op)
	f.finish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded})
}

// failKind ends the operation in flight as failed through the terminal transition with the
// failed kind, NULL when failedKind is empty.
func (f deliveryOutboxFixture) failKind(t *testing.T, env ports.DeliveryEnvironment, op string, failedKind ports.DeliveryOperationKind) error {
	t.Helper()
	return f.failWith(t, env, op, string(events.FailureDelivery), failedKind)
}

// failWith ends the operation in flight as failed with the reason code and the failed kind,
// NULL when failedKind is empty.
func (f deliveryOutboxFixture) failWith(t *testing.T, env ports.DeliveryEnvironment, op, reasonCode string, failedKind ports.DeliveryOperationKind) error {
	t.Helper()
	tx := f.beginOwner(t)
	var kind *string
	if failedKind != "" {
		k := string(failedKind)
		kind = &k
	}
	var outcome string
	if err := tx.QueryRow(context.Background(), `SELECT outcome FROM delivery_finish_operation($1, $2::uuid, $3::uuid,
		(SELECT revision FROM delivery_operations WHERE environment_uid = $2::uuid AND operation_id = $3::uuid), 'failed', $4, '', $5)`,
		doutTenant, env.UID, op, reasonCode, kind).Scan(&outcome); err != nil {
		_ = tx.Rollback(context.Background())
		return err
	}
	return tx.Commit(context.Background())
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// A deploy, rollback and promote name a release of their environment that exists, checked
// when the transaction commits: the trigger checks every kind that carries a release, not
// the deploy alone.
func TestDeliveryReleaseKindsNameAReleaseThatExists(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-release", "cell-0")
	source := f.environment(t, doutTenant, "kinds-release-src", "cell-0")
	for _, kind := range []ports.DeliveryOperationKind{ports.DeliveryOperationRollback, ports.DeliveryOperationPromote} {
		in := operationRequest(env, kind, uuid.NewString(), "missing-"+string(kind))
		if kind == ports.DeliveryOperationPromote {
			in.SourceEnvironmentUID = source.UID
		}
		tx, _ := f.begin(t, doutTenant)
		if _, err := f.outbox.RequestOperation(asTenant(doutTenant), tx, in); err != nil {
			t.Fatalf("%s: the request: %v", kind, err)
		}
		err := tx.Tx.Commit(asTenant(doutTenant))
		if sqlState(err) != "LD037" {
			t.Fatalf("%s naming a release that does not exist commits with %v, want LD037", kind, err)
		}
	}
}

// A change of configuration names no release, and its environment is live when its
// transaction commits.
func TestDeliveryConfigurationKindsNameNoReleaseAndALiveEnvironment(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-config", "cell-0")
	for _, kind := range []ports.DeliveryOperationKind{ports.DeliveryOperationScale, ports.DeliveryOperationPause,
		ports.DeliveryOperationResume, ports.DeliveryOperationDomain} {
		op := uuid.NewString()
		got := f.ask(t, change(env, kind, op, 1))
		if got.State != ports.DeliveryOperationStarting && got.State != ports.DeliveryOperationPending {
			t.Fatalf("%s: %+v, want it starting or waiting", kind, got)
		}
		var release *string
		if err := f.admin.QueryRow(context.Background(), `SELECT release_id FROM delivery_operations
			WHERE environment_uid = $1 AND operation_id = $2`, env.UID, op).Scan(&release); err != nil || release != nil {
			t.Fatalf("%s: release %v, %v, want none", kind, release, err)
		}
	}

	// The environment deleted in the change's own transaction: refused when it commits.
	gone := f.environment(t, doutTenant, "kinds-config-gone", "cell-0")
	ctx := context.Background()
	tx, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	in := change(gone, ports.DeliveryOperationScale, uuid.NewString(), 1)
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT * FROM delivery_request_operation($1, $2::uuid, $3::uuid, 'scale', $4, NULL, NULL,
		NULL, '', $5::jsonb, NULL)`, doutTenant, gone.UID, in.OperationID, in.RequestDigest, string(in.Configuration)); err != nil {
		t.Fatalf("the change: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE delivery_environments SET deleted_at = now() WHERE environment_uid = $1`, gone.UID); err != nil {
		t.Fatalf("delete the environment: %v", err)
	}
	if err := tx.Commit(ctx); sqlState(err) != "LD001" {
		t.Fatalf("a change of a deleted environment commits with %v, want LD001", err)
	}

	// A change of configuration that names a release is refused by the row itself.
	tx2, err := f.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx2.Rollback(ctx) }()
	_, err = tx2.Exec(ctx, `INSERT INTO delivery_operations (environment_uid, operation_id, tenant_id, operation_kind,
		release_id, state, request_digest, configuration, configuration_seq, starting_at)
		VALUES ($1, $2, $3, 'scale', 'rel-1', 'starting', $4, '{"value":1}', 99, now())`,
		env.UID, uuid.NewString(), doutTenant, in.RequestDigest)
	if sqlState(err) != "23514" {
		t.Fatalf("a scale naming a release: %v, want a check violation", err)
	}
}

// A change asked for while nothing runs starts with no revision; the worker's render records
// it on the release the environment serves, with the active changes and its own.
func TestDeliveryAChangeStartsAndIsRenderedOnTheServedRelease(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-render", "cell-0")
	deploy := uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, deploy, "v1"))
	f.succeed(t, env, deploy)

	scale := uuid.NewString()
	got := f.ask(t, change(env, ports.DeliveryOperationScale, scale, 2))
	if got.Outcome != ports.DeliveryRequestStarted || got.State != ports.DeliveryOperationStarting || got.Revision != 0 {
		t.Fatalf("the change = %+v, want started with no revision", got)
	}
	if all, _ := f.commandsOf(t, env); all != 1 {
		t.Fatalf("commands %d while the change starts, want the deploy's alone", all)
	}
	in, outcome, revision := f.render(t, env, "scale-2")
	if outcome != ports.DeliveryRenderRendered || revision != 2 || in.ReleaseID != releaseOf(env, "v1") {
		t.Fatalf("render: %s at %d on %q, want rendered at 2 on the deploy's release", outcome, revision, in.ReleaseID)
	}
	if len(in.Configurations) != 1 || in.Configurations[0].OperationID != scale || string(in.Configurations[0].Configuration) != `{"app": "web", "replicas": 2}` {
		t.Fatalf("configurations = %+v, want the scale alone", in.Configurations)
	}
	row := f.wantState(t, env, scale, "in_flight")
	if row.RenderedConfiguration["scale"] != scale {
		t.Fatalf("rendered configuration %+v, want the scale", row.RenderedConfiguration)
	}
	// Recorded again, the same render changes nothing: one revision.
	if outcome, _, err := f.renders().RecordRender(context.Background(), in, snapshotOf("render:scale-2")); err != nil || outcome != ports.DeliveryRenderReplayed {
		t.Fatalf("the render again: %s, %v, want replayed", outcome, err)
	}
	if f.lastRevision(t, env) != 2 {
		t.Fatalf("last revision %d, want 2", f.lastRevision(t, env))
	}
	f.succeed(t, env, scale)
	if ev := f.events(t, env, scale); len(ev) != 1 || ev[0].Type != "scale.succeeded" || ev[0].Payload["configuration"] == nil {
		t.Fatalf("events = %+v, want one scale.succeeded with its configuration", ev)
	}
}

// B24 and the model's counterexample of #1628 (FoldIntoNewDeploy): deploy 2 in flight,
// change 2 pending, deploy 3 asked for (it folds the change), deploy 2 succeeds, deploy 3
// fails on its release: change 2 is handed on, starts as a set of its own, and reaches the
// cell.
func TestDeliveryAChangeFoldedIntoADeployThatFailsStillArrives(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-b24", "cell-0")
	d1, d2, d3, c2 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	f.ask(t, change(env, ports.DeliveryOperationScale, c2, 2))
	if got := f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d3, "v3")); got.State != ports.DeliveryOperationPending {
		t.Fatalf("deploy 3 = %+v, want pending", got)
	}
	if row := f.wantState(t, env, c2, "pending"); row.FoldedInto == nil || *row.FoldedInto != d3 {
		t.Fatalf("change 2 = %+v, want folded into deploy 3", row)
	}
	f.succeed(t, env, d2)
	// Deploy 3 was asked for with a snapshot rendered before change 2's version: it starts
	// to be rendered again, with the change.
	f.wantState(t, env, d3, "starting")
	f.rendered(t, env, "v3")
	if row := f.op(t, env, d3); row.RenderedConfiguration["scale"] != c2 {
		t.Fatalf("deploy 3 rendered %+v, want change 2 in it", row.RenderedConfiguration)
	}
	if err := f.failKind(t, env, d3, ""); err != nil {
		t.Fatalf("deploy 3 fails: %v", err)
	}
	if row := f.wantState(t, env, c2, "starting"); row.FoldedInto != nil {
		t.Fatalf("change 2 after deploy 3 failed = %+v, want it starting as its own set", row)
	}
	in, _, _ := f.render(t, env, "scale-2")
	if in.ReleaseID != releaseOf(env, "v2") {
		t.Fatalf("change 2 renders release %q, want deploy 2's, the one served", in.ReleaseID)
	}
	f.succeed(t, env, c2)
	if ev := f.events(t, env, c2); len(ev) != 1 || ev[0].Type != "scale.succeeded" {
		t.Fatalf("events of change 2 = %+v, want one scale.succeeded", ev)
	}
}

// A rollback asked for with a scale pending carries the scale (slice 1's case, outside the
// model's release numbers): the rollback renders the earlier release with the scale, and
// both succeed with one revision.
func TestDeliveryARollbackCarriesTheScaleThatWaited(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-rollback", "cell-0")
	d1, d2, scale, rb := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	f.ask(t, change(env, ports.DeliveryOperationScale, scale, 3))
	f.ask(t, operationRequest(env, ports.DeliveryOperationRollback, rb, "v1"))
	if row := f.wantState(t, env, scale, "pending"); row.FoldedInto == nil || *row.FoldedInto != rb {
		t.Fatalf("the scale = %+v, want folded into the rollback", row)
	}
	f.succeed(t, env, d2)
	in, _, revision := f.render(t, env, "rollback")
	if in.OperationID != rb || in.ReleaseID != releaseOf(env, "v1") || len(in.Configurations) != 1 || in.Configurations[0].OperationID != scale {
		t.Fatalf("render input = %+v, want the rollback of v1 with the scale", in)
	}
	f.succeed(t, env, rb)
	if row := f.wantState(t, env, scale, "succeeded"); row.Revision != nil {
		t.Fatalf("the scale = %+v, want succeeded with no revision of its own", row)
	}
	ev := f.events(t, env, scale)
	if len(ev) != 1 || ev[0].Payload["revision"] != float64(revision) || ev[0].Payload["folded_into"] != rb {
		t.Fatalf("events of the scale = %+v, want one naming the rollback's revision %d and the rollback", ev, revision)
	}
	if ev := f.events(t, env, rb); len(ev) != 1 || ev[0].Type != "rollback.succeeded" {
		t.Fatalf("events of the rollback = %+v, want rollback.succeeded", ev)
	}
}

// Inside a set a change supersedes only the change of its own kind (SameKindOnly): a newer
// scale replaces the older scale, the domain stays, and the set's carrier passes to the
// newer change of its kind.
func TestDeliveryAChangeSupersedesOnlyItsOwnKind(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-cross", "cell-0")
	d1, d2 := uuid.NewString(), uuid.NewString()
	s1, dom, s2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	f.ask(t, change(env, ports.DeliveryOperationScale, s1, 1))
	f.ask(t, change(env, ports.DeliveryOperationDomain, dom, 1))
	got := f.ask(t, change(env, ports.DeliveryOperationScale, s2, 2))
	if len(got.SupersededOperationIDs) != 1 || got.SupersededOperationIDs[0] != s1 {
		t.Fatalf("the newer scale = %+v, want it superseding the older scale alone", got)
	}
	if row := f.wantState(t, env, dom, "pending"); row.FoldedInto == nil || *row.FoldedInto != s2 {
		t.Fatalf("the domain = %+v, want it in the set the newer scale carries", row)
	}
	if ev := f.events(t, env, s1); len(ev) != 1 || ev[0].Type != "scale.superseded" {
		t.Fatalf("events of the older scale = %+v, want scale.superseded", ev)
	}
	f.succeed(t, env, d2)
	f.rendered(t, env, "set")
	f.succeed(t, env, s2)
	f.wantState(t, env, dom, "succeeded")
}

// A set whose apply fails fails every member with the same cause, the failed kind named in
// each event, none superseded; a deploy that fails because of a change it carries does the
// same.
func TestDeliveryAFailedApplyFailsTheWholeSet(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-apply", "cell-0")
	d1, d2, sc, dom := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))
	f.ask(t, change(env, ports.DeliveryOperationDomain, dom, 1))
	f.succeed(t, env, d2)
	f.rendered(t, env, "set")
	if err := f.failKind(t, env, sc, ports.DeliveryOperationPause); sqlState(err) != "LD006" {
		t.Fatalf("a set failing on a kind it does not carry: %v, want LD006", err)
	}
	if err := f.failKind(t, env, sc, ports.DeliveryOperationDomain); err != nil {
		t.Fatalf("the set fails on its domain: %v", err)
	}
	for _, op := range []string{sc, dom} {
		row := f.wantState(t, env, op, "failed")
		ev := f.events(t, env, op)
		if row.ReasonCode != string(events.FailureDelivery) || len(ev) != 1 || ev[0].Payload["failed_kind"] != "domain" {
			t.Fatalf("member %s = %+v with events %+v, want failed with the cause and the domain named", op, row, ev)
		}
	}
	if f.inflightOperation(t, env) != "" {
		t.Fatalf("in flight %q after the set failed, want none", f.inflightOperation(t, env))
	}
}

// A deploy asked for with a snapshot starts with it when the environment's configuration did
// not change meanwhile, and is rendered again when it did: both branches of the start.
func TestDeliveryAPendingDeployStartsWithItsSnapshotOnlyWhileTheConfigurationHolds(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-snapshot", "cell-0")
	d1, d2, d3, sc := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	if row := f.wantState(t, env, d2, "pending"); !row.HasSnapshot {
		t.Fatalf("deploy 2 = %+v, want it pending with its snapshot", row)
	}
	f.succeed(t, env, d1)
	if row := f.wantState(t, env, d2, "in_flight"); row.Revision == nil || *row.Revision != 2 || row.HasSnapshot {
		t.Fatalf("deploy 2 = %+v, want in flight at revision 2 with the snapshot it was asked with", row)
	}

	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d3, "v3"))
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))
	f.succeed(t, env, d2)
	if row := f.wantState(t, env, d3, "starting"); row.Revision != nil {
		t.Fatalf("deploy 3 after a change of configuration = %+v, want starting with no revision", row)
	}
}

// A change asked for while a deploy starts folds into that deploy, even with another deploy
// waiting (FoldIntoStartingDeploy); a render read before it is refused as changed.
func TestDeliveryAChangeFoldsIntoTheStartingDeploy(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-starting", "cell-0")
	d1, d2, d3, sc := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	noSnapshot := operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2")
	noSnapshot.Snapshot = nil
	if got := f.ask(t, noSnapshot); got.State != ports.DeliveryOperationStarting {
		t.Fatalf("deploy 2 with no snapshot = %+v, want starting", got)
	}
	before, ok, err := f.renders().RenderInput(context.Background(), env.UID)
	if err != nil || !ok {
		t.Fatalf("render input: %v, %v", ok, err)
	}
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d3, "v3"))
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))
	if row := f.wantState(t, env, sc, "pending"); row.FoldedInto == nil || *row.FoldedInto != d2 {
		t.Fatalf("the scale = %+v, want folded into the starting deploy 2", row)
	}
	if outcome, _, err := f.renders().RecordRender(context.Background(), before, snapshotOf("stale")); err != nil || outcome != ports.DeliveryRenderChanged {
		t.Fatalf("a render read before the scale: %s, %v, want changed", outcome, err)
	}
	f.rendered(t, env, "v2")
	if row := f.op(t, env, d2); row.RenderedConfiguration["scale"] != sc {
		t.Fatalf("deploy 2 rendered %+v, want the scale", row.RenderedConfiguration)
	}
}

// A render that cannot be made fails a starting deploy as its release would: its changes
// are handed on; for a set of changes it fails every member.
func TestDeliveryAFailedRenderEndsTheStartingOperation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-render-fail", "cell-0")
	d1, d2, sc := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	noSnapshot := operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2")
	noSnapshot.Snapshot = nil
	f.ask(t, noSnapshot)
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))
	deploy2 := f.renderInput(t, env)
	if outcome := f.failRender(t, deploy2, "the render failed"); outcome != ports.DeliveryRenderFailed {
		t.Fatalf("fail the render: %s, want failed", outcome)
	}
	if row := f.wantState(t, env, d2, "failed"); row.ReasonCode != string(events.FailureManifest) || row.Revision != nil {
		t.Fatalf("deploy 2 = %+v, want failed on its render with no revision", row)
	}
	f.wantState(t, env, sc, "starting")
	if outcome := f.failRender(t, deploy2, "again"); outcome != ports.DeliveryRenderNotStarting {
		t.Fatalf("fail deploy 2 again: %s, want not starting", outcome)
	}
	if outcome := f.failRender(t, f.renderInput(t, env), "the set's render failed"); outcome != ports.DeliveryRenderFailed {
		t.Fatalf("fail the set's render: %s, want failed", outcome)
	}
	f.wantState(t, env, sc, "failed")
	if all, _ := f.commandsOf(t, env); all != 1 {
		t.Fatalf("commands %d, want the first deploy's alone", all)
	}
}

// A change of configuration is never cancelled; a pending deploy that is cancelled hands its
// changes on as a set of their own; a starting deploy is cancelled with no command and hands
// its changes on too. A cancelled rollback reports rollback.cancelled.
func TestDeliveryCancellationWithChangesOfConfiguration(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-cancel", "cell-0")
	d1, d2, rb, sc := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	f.ask(t, operationRequest(env, ports.DeliveryOperationRollback, rb, "v1"))
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))

	_, err := generatedCancel(t, f, env, sc)
	if sqlState(err) != "LD005" {
		t.Fatalf("cancel a scale: %v, want LD005", err)
	}
	if _, err := generatedCancel(t, f, env, rb); err != nil {
		t.Fatalf("cancel the pending rollback: %v", err)
	}
	if ev := f.events(t, env, rb); len(ev) != 1 || ev[0].Type != "rollback.cancelled" {
		t.Fatalf("events of the rollback = %+v, want rollback.cancelled", ev)
	}
	if row := f.wantState(t, env, sc, "pending"); row.FoldedInto != nil {
		t.Fatalf("the scale = %+v, want it the pending set's carrier", row)
	}
}

// generatedCancel cancels op through delivery_cancel under the tenant's scope.
func generatedCancel(t *testing.T, f deliveryOutboxFixture, env ports.DeliveryEnvironment, op string) (string, error) {
	t.Helper()
	tx := f.beginOwner(t)
	var outcome string
	if err := tx.QueryRow(context.Background(), `SELECT outcome FROM delivery_cancel($1, $2::uuid, $3::uuid)`,
		doutTenant, env.UID, op).Scan(&outcome); err != nil {
		_ = tx.Rollback(context.Background())
		return "", err
	}
	return outcome, tx.Commit(context.Background())
}

// A direct start takes no configuration version: refused once the environment had a change
// of configuration.
func TestDeliveryADirectStartIsRefusedAfterAChangeOfConfiguration(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-begin", "cell-0")
	d1, sc := uuid.NewString(), uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))
	f.rendered(t, env, "scale")
	f.succeed(t, env, sc)
	if _, err := f.tryBegin(t, operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "v2")); !errors.Is(err, ports.ErrDeliveryConfigurationChanged) {
		t.Fatalf("a direct start after a change: %v, want ErrDeliveryConfigurationChanged", err)
	}
}

// A failed render read before a change moved into the starting deploy is not recorded: the
// failure may be of the value the newer change replaced.
func TestDeliveryAFailedRenderOfChangesThatMovedIsNotRecorded(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-fail-moved", "cell-0")
	d1, d2, s1, s2 := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	noSnapshot := operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2")
	noSnapshot.Snapshot = nil
	f.ask(t, noSnapshot)
	f.ask(t, change(env, ports.DeliveryOperationScale, s1, 1))
	before := f.renderInput(t, env)
	f.ask(t, change(env, ports.DeliveryOperationScale, s2, 2))
	if outcome := f.failRender(t, before, "scale 1 is out of range"); outcome != ports.DeliveryRenderChanged {
		t.Fatalf("a failure read before scale 2: %s, want changed", outcome)
	}
	f.wantState(t, env, d2, "starting")
	f.wantState(t, env, s1, "superseded")
	if row := f.wantState(t, env, s2, "pending"); row.FoldedInto == nil || *row.FoldedInto != d2 {
		t.Fatalf("scale 2 = %+v, want folded into deploy 2", row)
	}
}

// A deploy fails on the apply of a change it carries, and of no other kind.
func TestDeliveryADeployFailsOnlyOnAKindItCarries(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-failed-kind", "cell-0")
	d1, d2, d3, sc := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d3, "v3"))
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))
	f.succeed(t, env, d2)
	f.rendered(t, env, "v3")
	if err := f.failKind(t, env, d3, ports.DeliveryOperationPause); sqlState(err) != "LD006" {
		t.Fatalf("deploy 3 failing on a pause it does not carry: %v, want LD006", err)
	}
	if err := f.failKind(t, env, d3, ports.DeliveryOperationScale); err != nil {
		t.Fatalf("deploy 3 fails on its scale: %v", err)
	}
	if row := f.wantState(t, env, sc, "failed"); row.ReasonCode != string(events.FailureDelivery) {
		t.Fatalf("the scale = %+v, want failed with the deploy", row)
	}
}

// A starting deploy that is cancelled records no command and hands its changes on.
func TestDeliveryACancelledStartingDeployHandsItsChangesOn(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-cancel-starting", "cell-0")
	d1, d2, sc := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	noSnapshot := operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2")
	noSnapshot.Snapshot = nil
	f.ask(t, noSnapshot)
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))
	if _, err := generatedCancel(t, f, env, d2); err != nil {
		t.Fatalf("cancel the starting deploy: %v", err)
	}
	if row := f.wantState(t, env, d2, "cancelled"); row.Revision != nil {
		t.Fatalf("deploy 2 = %+v, want cancelled with no revision", row)
	}
	if ev := f.events(t, env, d2); len(ev) != 1 || ev[0].Type != "deploy.cancelled" {
		t.Fatalf("events of deploy 2 = %+v, want deploy.cancelled", ev)
	}
	if row := f.wantState(t, env, sc, "starting"); row.FoldedInto != nil {
		t.Fatalf("the scale = %+v, want it starting as its own set", row)
	}
	if all, _ := f.commandsOf(t, env); all != 1 {
		t.Fatalf("commands %d, want the first deploy's alone", all)
	}
}

// When a deploy fails on its release with a set of changes pending, its changes go to that
// set: a change of a kind the set has is superseded by it, another kind moves into it.
func TestDeliveryChangesOfAFailedDeployJoinThePendingSet(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-hand-on-set", "cell-0")
	d1, d2, d3 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	s1, dom, s2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d3, "v3"))
	f.ask(t, change(env, ports.DeliveryOperationScale, s1, 1))
	f.ask(t, change(env, ports.DeliveryOperationDomain, dom, 1))
	f.succeed(t, env, d2)
	f.rendered(t, env, "v3")
	f.ask(t, change(env, ports.DeliveryOperationScale, s2, 2))
	if row := f.wantState(t, env, s2, "pending"); row.FoldedInto != nil {
		t.Fatalf("scale 2 = %+v, want it the pending set's carrier", row)
	}
	if err := f.failKind(t, env, d3, ""); err != nil {
		t.Fatalf("deploy 3 fails: %v", err)
	}
	if row := f.wantState(t, env, s1, "superseded"); row.Superseded == nil || *row.Superseded != s2 {
		t.Fatalf("scale 1 = %+v, want superseded by scale 2", row)
	}
	f.wantState(t, env, s2, "starting")
	if row := f.wantState(t, env, dom, "pending"); row.FoldedInto == nil || *row.FoldedInto != s2 {
		t.Fatalf("the domain = %+v, want it in scale 2's set", row)
	}
}

// A caller that renders before it asks reads the configuration version and asks with it: the
// snapshot is used while the version holds, at a version above 0 too.
func TestDeliveryASnapshotRenderedAtTheCurrentVersionIsUsed(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-version", "cell-0")
	d1, sc, d2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 1))
	f.rendered(t, env, "scale")
	tx, _ := f.begin(t, doutTenant)
	version, err := f.wired().ConfigurationVersion(asTenant(doutTenant), tx, doutTenant, env.UID)
	if err != nil || version != 1 {
		t.Fatalf("configuration version = %d, %v, want 1", version, err)
	}
	_ = tx.Tx.Rollback(context.Background())
	in := operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2")
	in.ConfigurationVersion = version
	f.ask(t, in)
	f.succeed(t, env, sc)
	if row := f.wantState(t, env, d2, "in_flight"); row.Revision == nil {
		t.Fatalf("deploy 2 = %+v, want in flight with its snapshot", row)
	}
	// Another tenant reads no version of this environment.
	other, _ := f.begin(t, doutOther)
	if _, err := f.wired().ConfigurationVersion(asTenant(doutOther), other, doutOther, env.UID); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("another tenant's read: %v, want the environment unknown", err)
	}
}

// The terminal event carries the configuration the change asked for as it was asked, a zero
// bound included. Every kind's configuration is canonical, so no configuration holds a null.
func TestDeliveryTheEventKeepsTheConfigurationAsAskedFor(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-event-null", "cell-0")
	d1, sc := uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	in := change(env, ports.DeliveryOperationScale, sc, 1)
	in.Configuration = json.RawMessage(`{"app":"web","min_replicas":0,"max_replicas":2}`)
	f.ask(t, in)
	f.rendered(t, env, "scale")
	f.succeed(t, env, sc)
	ev := f.events(t, env, sc)
	if len(ev) != 1 {
		t.Fatalf("events = %+v, want one", ev)
	}
	got, _ := json.Marshal(ev[0].Payload["configuration"])
	if string(got) != `{"app":"web","max_replicas":2,"min_replicas":0}` {
		t.Fatalf("configuration in the event = %s, want it as asked for", got)
	}
}

// A deploy may fail on a change its render carried from an earlier revision, not only on
// one folded into it.
func TestDeliveryADeployFailsOnAChangeItsRenderCarried(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-failed-carried", "cell-0")
	d1, sc, d2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, change(env, ports.DeliveryOperationScale, sc, 9))
	f.rendered(t, env, "scale")
	if err := f.failKind(t, env, sc, ports.DeliveryOperationScale); err != nil {
		t.Fatalf("the scale fails on its apply: %v", err)
	}
	noSnapshot := operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2")
	noSnapshot.Snapshot = nil
	f.ask(t, noSnapshot)
	f.rendered(t, env, "v2")
	if row := f.op(t, env, d2); row.RenderedConfiguration["scale"] != sc {
		t.Fatalf("deploy 2 rendered %+v, want the scale still wanted", row.RenderedConfiguration)
	}
	if err := f.failKind(t, env, d2, ports.DeliveryOperationScale); err != nil {
		t.Fatalf("deploy 2 fails on the scale it carried: %v", err)
	}
	f.wantState(t, env, d2, "failed")
}

// The worker's store against the database: it lists the starting environment, an empty
// snapshot asked for is none, and a snapshot the database cannot read is refused for good.
func TestDeliveryTheRenderStoreAgainstTheDatabase(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-render-store", "cell-0")
	d1, d2 := uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	empty := operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2")
	empty.Snapshot = []byte{}
	if got := f.ask(t, empty); got.State != ports.DeliveryOperationStarting {
		t.Fatalf("a deploy with an empty snapshot = %+v, want starting", got)
	}
	listed := false
	after := ""
	for {
		page, err := f.renders().EnvironmentsToRender(context.Background(), after, 100)
		if err != nil {
			t.Fatalf("environments to render: %v", err)
		}
		for _, uid := range page {
			listed = listed || uid == env.UID
		}
		if len(page) < 100 {
			break
		}
		after = page[len(page)-1]
	}
	if !listed {
		t.Fatalf("environment %s is starting and not listed to render", env.UID)
	}
	in := f.renderInput(t, env)
	if _, _, err := f.renders().RecordRender(context.Background(), in, []byte("not json")); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("a snapshot that is not JSON: %v, want ErrDeliveryInvalidRequest", err)
	}
	f.wantState(t, env, d2, "starting")
}

// The request refuses a domain list outside the contract before the database, and records a
// canonical one as asked.
func TestDeliveryADomainChangeCarriesTheCanonicalList(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-domain-list", "cell-0")
	d1 := uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	dup := change(env, ports.DeliveryOperationDomain, uuid.NewString(), 1)
	dup.Configuration = json.RawMessage(`{"domains":[{"app":"web","host":"a.example.com","certificate_source":"cert_manager"},{"app":"api","host":"a.example.com","certificate_source":"cert_manager"}]}`)
	if _, err := f.tryAsk(t, dup); !errors.Is(err, ports.ErrDeliveryDuplicateDomain) {
		t.Fatalf("a host listed twice: %v, want ErrDeliveryDuplicateDomain", err)
	}
	dom := uuid.NewString()
	in := change(env, ports.DeliveryOperationDomain, dom, 1)
	f.ask(t, in)
	var recorded []byte
	if err := f.admin.QueryRow(context.Background(), `SELECT configuration FROM delivery_operations
		WHERE environment_uid = $1 AND operation_id = $2`, env.UID, dom).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	var got, want ports.DomainConfiguration
	if err := json.Unmarshal(recorded, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(in.Configuration, &want); err != nil {
		t.Fatal(err)
	}
	if len(got.Domains) != 1 || got.Domains[0] != want.Domains[0] {
		t.Fatalf("recorded %s, want %s", recorded, in.Configuration)
	}
}

// The configuration operations migration redefines delivery_reason_code_fits after the
// refusal reason codes migration: a change of configuration starts with the empty code, and
// an operation still fails with ENVIRONMENT_RECOVERING or DELIVERY_OPERATION_CONFLICT.
func TestDeliveryTheReasonCodesTakeTheStartingStateAndTheRefusalCodes(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-codes", "cell-0")
	deploy := uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, deploy, "v1"))
	f.succeed(t, env, deploy)

	refused := uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, refused, "v2"))
	f.wantState(t, env, refused, "in_flight")
	f.acknowledged(t, env, "uid-"+refused)
	if err := f.failWith(t, env, refused, string(events.FailureDeliveryConflict), ""); err != nil {
		t.Fatalf("the deploy fails with DELIVERY_OPERATION_CONFLICT: %v", err)
	}
	if row := f.wantState(t, env, refused, "failed"); row.ReasonCode != "DELIVERY_OPERATION_CONFLICT" {
		t.Fatalf("the deploy = %+v, want failed with DELIVERY_OPERATION_CONFLICT", row)
	}

	scale := uuid.NewString()
	if got := f.ask(t, change(env, ports.DeliveryOperationScale, scale, 2)); got.State != ports.DeliveryOperationStarting {
		t.Fatalf("the change = %+v, want starting", got)
	}
	f.wantState(t, env, scale, "starting")
	f.rendered(t, env, "scale-2")
	f.acknowledged(t, env, "uid-"+scale)
	if err := f.failWith(t, env, scale, string(events.FailureEnvironmentRecovering), ports.DeliveryOperationScale); err != nil {
		t.Fatalf("the change fails with ENVIRONMENT_RECOVERING: %v", err)
	}
	if row := f.wantState(t, env, scale, "failed"); row.ReasonCode != "ENVIRONMENT_RECOVERING" {
		t.Fatalf("the change = %+v, want failed with ENVIRONMENT_RECOVERING", row)
	}
}

// candidateOutcome asks, as the cell of env and on the worker pool the cell gateway answers
// on (PostgresDeliveryOutbox.CandidateOutcomes), how the operation of revision stands.
func (f deliveryOutboxFixture) candidateOutcome(t *testing.T, env ports.DeliveryEnvironment, revision int64) string {
	t.Helper()
	got, err := f.renders().CandidateOutcomes(context.Background(), env.CellID,
		[]ports.DeliveryCandidate{{EnvironmentUID: env.UID, PlacementEpoch: env.PlacementEpoch, Revision: revision}})
	if err != nil || len(got) != 1 {
		t.Fatalf("candidate outcome of revision %d: %+v, %v", revision, got, err)
	}
	return got[0].Outcome
}

// A cell asks for the outcome of the candidate it holds. A change that starts has no
// revision, so no cell holds it; once rendered, its revision is in flight as a deploy's is,
// and it succeeds with the change's terminal.
func TestDeliveryTheCellLearnsTheOutcomeOfARenderedChange(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "kinds-outcome", "cell-0")
	deploy := uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, deploy, "v1"))
	f.succeed(t, env, deploy)

	scale := uuid.NewString()
	if got := f.ask(t, change(env, ports.DeliveryOperationScale, scale, 2)); got.State != ports.DeliveryOperationStarting {
		t.Fatalf("the change = %+v, want starting", got)
	}
	if got := f.candidateOutcome(t, env, 2); got != ports.DeliveryCandidateNone {
		t.Fatalf("revision 2 before the render: %s, want none", got)
	}
	revision := f.rendered(t, env, "scale-2")
	if got := f.candidateOutcome(t, env, revision); got != ports.DeliveryCandidateInFlight {
		t.Fatalf("the rendered change at %d: %s, want in_flight", revision, got)
	}
	f.succeed(t, env, scale)
	if got := f.candidateOutcome(t, env, revision); got != ports.DeliveryCandidateSucceeded {
		t.Fatalf("the change at %d after its terminal: %s, want succeeded", revision, got)
	}
}

// The progress deadline ends a change of configuration as it ends a deploy (migration
// delivery_progress_deadline_fail): a scale rendered and in flight whose components never
// become Ready fails once the budget is counted, with PROGRESS_DEADLINE_EXCEEDED and its own
// kind's terminal, scale.failed.
func TestDeliveryTheProgressDeadlineFailsARenderedChange(t *testing.T) {
	f := newDecisionFixture(t)
	env := f.environment(t, doutTenant, "kinds-deadline", "cell-0")
	deploy := uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, deploy, "v1"))
	f.succeed(t, env, deploy)

	scale := uuid.NewString()
	if got := f.ask(t, change(env, ports.DeliveryOperationScale, scale, 2)); got.State != ports.DeliveryOperationStarting {
		t.Fatalf("the change = %+v, want starting", got)
	}
	revision := f.rendered(t, env, "scale-2")
	f.acknowledged(t, env, "uid-scale")
	s := uuid.NewString()
	f.observe(t, env.CellID, s, 1)
	f.statusIn(t, env, "uid-scale", s, 1, false, component(env, revision, "web", "Progressing"))
	f.elapse(t, env.CellID, progressBudget)
	f.observe(t, env.CellID, s, 2)
	f.statusIn(t, env, "uid-scale", s, 2, false, component(env, revision, "web", "Progressing"))

	d := f.fail(t, env, scale)
	if d.Outcome != ports.DeliveryDecisionFailed || d.OperationID != scale || d.Revision != revision {
		t.Fatalf("progress deadline of the change = %+v, want failed for %s at revision %d", d, scale, revision)
	}
	f.ended(t, env, scale, "failed", 1)
	if _, code := f.operationState(t, env, scale); code != "PROGRESS_DEADLINE_EXCEEDED" {
		t.Fatalf("the change ended with reason code %q, want PROGRESS_DEADLINE_EXCEEDED", code)
	}
	if e := f.events(t, env, scale); e[0].Type != "scale.failed" {
		t.Fatalf("terminal event = %+v, want scale.failed", e[0])
	}
}
