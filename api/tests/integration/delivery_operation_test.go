// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The operations of the delivery path and their terminal transitions (migration 000106, §3.1
// of the operator plan) against a real PostgreSQL. An operation starts on the request role,
// in the caller's transaction (delivery_begin_operation); it ends in
// delivery_finish_operation, which no serving role executes: each terminal decision is a
// function of its own that calls it as the schema's owner. These tests call it as the
// schema's owner, the role those functions run as. What a terminal transition writes is read
// back from the tables: the ACTIVE pointer, the operation's end and the event in
// platform_events. The outbox's fixture and helpers are in delivery_outbox_test.go and
// delivery_acknowledgement_test.go.

// finishing is one call of delivery_finish_operation.
type finishing struct {
	env        ports.DeliveryEnvironment
	operation  string
	revision   int64 // the revision the caller decided about; 0 means the operation's own
	transition ports.DeliveryTransition
	reasonCode events.FailureReason
	reason     string
}

// finishIn ends the operation inside tx, a transaction of the schema's owner scoped to the
// tenant, and returns the outcome and the event's ID.
func finishIn(ctx context.Context, tx pgx.Tx, f finishing) (string, int64, error) {
	revision := f.revision
	if revision == 0 {
		err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT revision FROM delivery_operations
			WHERE environment_uid = $1 AND operation_id = $2), 1)`, f.env.UID, f.operation).Scan(&revision)
		if err != nil {
			return "", 0, err
		}
	}
	var outcome string
	var eventID int64
	err := tx.QueryRow(ctx, `SELECT outcome, event_id FROM delivery_finish_operation($1, $2::uuid, $3::uuid, $4, $5, $6, $7)`,
		doutTenant, f.env.UID, f.operation, revision, string(f.transition), string(f.reasonCode), f.reason).Scan(&outcome, &eventID)
	return outcome, eventID, err
}

// owner is a pool of the schema's owner, the role the migrations ran as and the SECURITY
// DEFINER functions run as.
func (f deliveryOutboxFixture) owner(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ownerPools.Lock()
	defer ownerPools.Unlock()
	if p, ok := ownerPools.byTest[t.Name()]; ok {
		return p
	}
	p := poolFor(t, dsnOrSkip(t, "DATABASE_URL"))
	ownerPools.byTest[t.Name()] = p
	t.Cleanup(func() {
		ownerPools.Lock()
		delete(ownerPools.byTest, t.Name())
		ownerPools.Unlock()
	})
	return p
}

// ownerPools holds one owner pool per test, so a test that finishes many operations does
// not open a pool for each.
var ownerPools = struct {
	sync.Mutex
	byTest map[string]*pgxpool.Pool
}{byTest: map[string]*pgxpool.Pool{}}

// beginOwner opens a transaction of the schema's owner scoped to the tenant.
func (f deliveryOutboxFixture) beginOwner(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := f.owner(t).Begin(context.Background())
	if err != nil {
		t.Fatalf("begin owner: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(context.Background(), `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
		t.Fatal(err)
	}
	return tx
}

// beginSettler opens a transaction that may settle an operation, with its backend PID: the
// schema's owner, scoped to the tenant. The request role settles nothing (000113), and the
// worker calls the settlement alone in its transaction (000098), so a test that records and
// settles in one transaction, or settles beside another statement, runs as the owner.
func (f deliveryOutboxFixture) beginSettler(t *testing.T) (*db.PgxTxAdapter, int32) {
	t.Helper()
	tx := f.beginOwner(t)
	var pid int32
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatalf("backend pid: %v", err)
	}
	return &db.PgxTxAdapter{Tx: tx}, pid
}

func (f deliveryOutboxFixture) tryFinish(t *testing.T, fin finishing) (string, int64, error) {
	t.Helper()
	tx := f.beginOwner(t)
	outcome, id, err := finishIn(context.Background(), tx, fin)
	if err != nil {
		_ = tx.Rollback(context.Background())
		return "", 0, err
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatalf("commit the finish: %v", err)
	}
	return outcome, id, nil
}

func (f deliveryOutboxFixture) finish(t *testing.T, fin finishing) int64 {
	t.Helper()
	outcome, id, err := f.tryFinish(t, fin)
	if err != nil || outcome != "finished" {
		t.Fatalf("finish %s as %s: %s, %v", fin.operation, fin.transition, outcome, err)
	}
	return id
}

// operationRequest is a request to start an operation of kind with its own content.
func operationRequest(env ports.DeliveryEnvironment, kind ports.DeliveryOperationKind, operationID, content string) ports.DeliveryOperationRequest {
	rev := deliveryRequest(doutTenant, env, operationID, content)
	rev.OperationKind = kind
	return ports.DeliveryOperationRequest{DeliveryRevisionRequest: rev, ReleaseID: releaseOf(env, content), CorrelationID: "corr-" + content}
}

// releaseOf is the release operationRequest names for content: one per environment, since
// a release belongs to one environment.
func releaseOf(env ports.DeliveryEnvironment, content string) string {
	return "rel-" + env.UID + "-" + content
}

// ensureRelease records, unless it exists, the READY release a deploy through the outbox
// records with its operation, with the project and build it refers to: a deploy, rollback
// or promote names a release of its environment that exists (delivery_configuration_operations).
func (f deliveryOutboxFixture) ensureRelease(t *testing.T, tenant, environmentUID, releaseID string) {
	t.Helper()
	ctx := context.Background()
	var project, environment string
	if err := f.admin.QueryRow(ctx, `SELECT project_id, environment FROM delivery_environments WHERE environment_uid = $1`,
		environmentUID).Scan(&project, &environment); err != nil {
		t.Fatalf("environment %s of release %s: %v", environmentUID, releaseID, err)
	}
	projectRef := "prj-dout-" + project
	build := "bld-dout-" + uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO projects (id, tenant_id, name, created_by) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			[]any{projectRef, tenant, project, doutOwner}},
		{`INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by)
			VALUES ($1, $2, $3, $4, 'RELEASING', $5, $6)`,
			[]any{build, tenant, project, environment, "corr-" + build, doutOwner}},
		{`INSERT INTO releases (id, build_id, tenant_id, project_id, environment, status, correlation_id, created_by)
			VALUES ($1, $2, $3, $4, $5, 'READY', $6, $7) ON CONFLICT (id) DO NOTHING`,
			[]any{releaseID, build, tenant, project, environment, "corr-" + build, doutOwner}},
	} {
		if _, err := f.admin.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed release %s: %s: %v", releaseID, q.sql, err)
		}
	}
}

// withRelease is in, after its release is recorded, unless one is: every deploy, promote and
// rollback names a release of its environment that exists (migrations 000114 and 000122).
func (f deliveryOutboxFixture) withRelease(t *testing.T, in ports.DeliveryOperationRequest) ports.DeliveryOperationRequest {
	t.Helper()
	if !ports.DeliveryConfigurationKinds[in.OperationKind] && in.ReleaseID != "" {
		f.ensureRelease(t, in.TenantID, in.EnvironmentUID, in.ReleaseID)
	}
	return in
}

func (f deliveryOutboxFixture) tryBegin(t *testing.T, in ports.DeliveryOperationRequest) (ports.DeliveryRevision, error) {
	t.Helper()
	in = f.withRelease(t, in)
	tx, _ := f.begin(t, doutTenant)
	rev, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, in)
	if err != nil {
		_ = tx.Tx.Rollback(context.Background())
		return rev, err
	}
	if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return rev, nil
}

func (f deliveryOutboxFixture) beginOp(t *testing.T, in ports.DeliveryOperationRequest) ports.DeliveryRevision {
	t.Helper()
	rev, err := f.tryBegin(t, in)
	if err != nil {
		t.Fatalf("begin %s %s: %v", in.OperationKind, in.OperationID, err)
	}
	return rev
}

// acknowledged claims the environment's pending command and acknowledges it, as the cell's
// agent does after it wrote the release and read it back.
func (f deliveryOutboxFixture) acknowledged(t *testing.T, env ports.DeliveryEnvironment, uid string) {
	t.Helper()
	got := f.claim(t, env.CellID)
	if len(got) != 1 {
		t.Fatalf("claim = %+v, want one command", got)
	}
	f.acknowledge(t, ackOf(got[0], uid, got[0].Revision))
}

func (f deliveryOutboxFixture) activeRevision(t *testing.T, env ports.DeliveryEnvironment) *int64 {
	t.Helper()
	var active *int64
	if err := f.admin.QueryRow(context.Background(), `SELECT active_revision FROM delivery_environments WHERE environment_uid = $1`, env.UID).Scan(&active); err != nil {
		t.Fatal(err)
	}
	return active
}

type terminalEvent struct {
	ID            int64
	Key           string
	Type          string
	CorrelationID *string
	Payload       map[string]any
}

// events returns every platform event of the operation, oldest first.
func (f deliveryOutboxFixture) events(t *testing.T, env ports.DeliveryEnvironment, operationID string) []terminalEvent {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT id, idempotency_key, event_type, correlation_id, payload
		FROM platform_events WHERE source = 'loop-runtime-api' AND idempotency_key LIKE $1 ORDER BY id`,
		"delivery/"+env.UID+"/"+operationID+"/%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []terminalEvent
	for rows.Next() {
		var e terminalEvent
		var raw []byte
		if err := rows.Scan(&e.ID, &e.Key, &e.Type, &e.CorrelationID, &raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &e.Payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f deliveryOutboxFixture) operationState(t *testing.T, env ports.DeliveryEnvironment, operationID string) (state, reasonCode string) {
	t.Helper()
	if err := f.admin.QueryRow(context.Background(), `SELECT state, reason_code FROM delivery_operations
		WHERE environment_uid = $1 AND operation_id = $2`, env.UID, operationID).Scan(&state, &reasonCode); err != nil {
		t.Fatal(err)
	}
	return state, reasonCode
}

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// Each operation of the §3.1 table that starts here ends in success: the ACTIVE pointer
// moves to its revision, the operation records its end, and one terminal event of the
// operation's type is written under delivery/<environment>/<operation>/succeeded, in the
// same transaction. The environment then admits its next operation.
func TestDeliveryOperationSucceedsMovingThePointerWithOneEvent(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	source := f.environment(t, doutTenant, "op-ok-src", "cell-0")
	env := f.environment(t, doutTenant, "op-ok", "cell-0")

	srcDeploy := uuid.NewString()
	f.beginOp(t, operationRequest(source, ports.DeliveryOperationDeploy, srcDeploy, "src-v1"))
	f.acknowledged(t, source, "uid-src")
	f.finish(t, finishing{env: source, operation: srcDeploy, transition: ports.DeliveryTransitionSucceeded})

	cases := []struct {
		kind      ports.DeliveryOperationKind
		eventType string
		source    string
	}{
		{ports.DeliveryOperationDeploy, "deploy.succeeded", ""},
		{ports.DeliveryOperationRollback, "rollback.succeeded", ""},
		{ports.DeliveryOperationPromote, "deploy.succeeded", source.UID},
	}
	for i, c := range cases {
		op := uuid.NewString()
		in := operationRequest(env, c.kind, op, string(c.kind))
		in.SourceEnvironmentUID = c.source
		rev := f.beginOp(t, in)
		if rev.Replayed || rev.Revision != int64(i+1) {
			t.Fatalf("%s: revision %+v, want the new revision %d", c.kind, rev, i+1)
		}
		f.acknowledged(t, env, "uid-"+string(c.kind))
		eventID := f.finish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded})

		if got := f.activeRevision(t, env); got == nil || *got != rev.Revision {
			t.Fatalf("%s: ACTIVE pointer %v, want revision %d", c.kind, got, rev.Revision)
		}
		if state, code := f.operationState(t, env, op); state != "succeeded" || code != "" {
			t.Fatalf("%s: operation ended %s (%q), want succeeded", c.kind, state, code)
		}
		if got := f.inflightOperation(t, env); got != "" {
			t.Fatalf("%s: operation %s still in flight after its success", c.kind, got)
		}
		evs := f.events(t, env, op)
		if len(evs) != 1 || evs[0].ID != eventID {
			t.Fatalf("%s: events %+v, want the one event %d", c.kind, evs, eventID)
		}
		e := evs[0]
		if e.Key != "delivery/"+env.UID+"/"+op+"/succeeded" || e.Type != c.eventType {
			t.Fatalf("%s: event %s %s, want key delivery/%s/%s/succeeded and type %s", c.kind, e.Key, e.Type, env.UID, op, c.eventType)
		}
		if e.CorrelationID == nil || *e.CorrelationID != "corr-"+string(c.kind) {
			t.Fatalf("%s: correlation %v", c.kind, e.CorrelationID)
		}
		// The function writes the event as any writer does: its payload names its own id.
		if e.Payload["event_id"] != strconv.FormatInt(e.ID, 10) {
			t.Errorf("%s: payload event_id = %v, want the event's id %d as a string", c.kind, e.Payload["event_id"], e.ID)
		}
		want := map[string]any{
			"event": c.eventType, "deploy_id": op, "operation_id": op, "operation": string(c.kind),
			"project": "proj-op-ok", "environment": "op-ok", "environment_uid": env.UID,
			"revision": float64(rev.Revision), "release_id": releaseOf(env, string(c.kind)), "status": "success",
		}
		if c.source != "" {
			want["source_environment"] = "op-ok-src"
		}
		for k, v := range want {
			if e.Payload[k] != v {
				t.Errorf("%s: payload %s = %v, want %v", c.kind, k, e.Payload[k], v)
			}
		}
		for _, k := range []string{"reason_code", "reason"} {
			if _, ok := e.Payload[k]; ok {
				t.Errorf("%s: a success carries %s", c.kind, k)
			}
		}
		if c.source == "" {
			if _, ok := e.Payload["source_environment"]; ok {
				t.Errorf("%s: payload names a source", c.kind)
			}
		}
	}
	// The promote moved the target's pointer and left the source's.
	if got := f.activeRevision(t, source); got == nil || *got != 1 {
		t.Fatalf("the source's pointer is %v after the promote, want its own revision 1", got)
	}
}

// A failure and a cancellation keep the ACTIVE pointer where it was, record the stable reason
// code with the free text, write one event of the operation's type, and let the next
// operation start.
func TestDeliveryOperationFailureKeepsThePointerWithTheReasonCode(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-fail", "cell-0")
	first := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, first, "v1"))
	f.acknowledged(t, env, "uid-1")
	f.finish(t, finishing{env: env, operation: first, transition: ports.DeliveryTransitionSucceeded})

	cases := []struct {
		kind       ports.DeliveryOperationKind
		transition ports.DeliveryTransition
		code       events.FailureReason
		eventType  string
		status     string
	}{
		{ports.DeliveryOperationDeploy, ports.DeliveryTransitionFailed, events.FailureHealthProbe, "deploy.failed", "failed"},
		{ports.DeliveryOperationRollback, ports.DeliveryTransitionFailed, events.FailureProgressDeadline, "rollback.failed", "failed"},
		{ports.DeliveryOperationDeploy, ports.DeliveryTransitionCancelled, events.FailureCancelledByUser, "deploy.cancelled", "cancelled"},
		{ports.DeliveryOperationRollback, ports.DeliveryTransitionCancelled, events.FailureCancelledByUser, "rollback.cancelled", "cancelled"},
	}
	for _, c := range cases {
		op := uuid.NewString()
		f.beginOp(t, operationRequest(env, c.kind, op, string(c.kind)+string(c.transition)))
		f.finish(t, finishing{env: env, operation: op, transition: c.transition, reasonCode: c.code, reason: "component api is CrashLoopBackOff"})
		if got := f.activeRevision(t, env); got == nil || *got != 1 {
			t.Fatalf("%s %s: ACTIVE pointer %v, want it kept at 1", c.kind, c.transition, got)
		}
		if state, code := f.operationState(t, env, op); state != string(c.transition) || code != string(c.code) {
			t.Fatalf("%s: operation ended %s (%s), want %s (%s)", c.kind, state, code, c.transition, c.code)
		}
		if got := f.inflightOperation(t, env); got != "" {
			t.Fatalf("%s %s: operation %s still in flight", c.kind, c.transition, got)
		}
		evs := f.events(t, env, op)
		if len(evs) != 1 || evs[0].Type != c.eventType || evs[0].Key != "delivery/"+env.UID+"/"+op+"/"+string(c.transition) {
			t.Fatalf("%s %s: events %+v, want one %s", c.kind, c.transition, evs, c.eventType)
		}
		p := evs[0].Payload
		if p["reason_code"] != string(c.code) || p["reason"] != "component api is CrashLoopBackOff" || p["status"] != c.status {
			t.Fatalf("%s %s: payload %v", c.kind, c.transition, p)
		}
	}
}

// The ACTIVE pointer never moves without the cell's acknowledgement of the revision, nor on
// a decision about another revision than the operation's, and never moves back: a rollback
// is a newer revision.
func TestDeliveryOperationSuccessNeedsTheAcknowledgement(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-ack", "cell-0")
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	_, _, err := f.tryFinish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded})
	if pgCode(err) != "LD032" {
		t.Fatalf("a success before the acknowledgement: %v, want LD032", err)
	}
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("ACTIVE pointer %v after a refused success", *got)
	}
	if evs := f.events(t, env, op); len(evs) != 0 {
		t.Fatalf("a refused success wrote %+v", evs)
	}
	f.acknowledged(t, env, "uid-1")
	// A decision about another revision than the operation's is refused, and changes nothing.
	for _, other := range []int64{2, -1} {
		_, _, err := f.tryFinish(t, finishing{env: env, operation: op, revision: other, transition: ports.DeliveryTransitionSucceeded})
		if pgCode(err) != "LD031" {
			t.Fatalf("a success decided about revision %d: %v, want LD031", other, err)
		}
	}
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("ACTIVE pointer %v after a decision about another revision", *got)
	}
	f.finish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded})

	// The acknowledgement of an earlier revision does not let a later one succeed.
	op2 := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationRollback, op2, "v2"))
	if _, _, err := f.tryFinish(t, finishing{env: env, operation: op2, transition: ports.DeliveryTransitionSucceeded}); pgCode(err) != "LD032" {
		t.Fatalf("a success of revision 2 with revision 1 acknowledged: %v, want LD032", err)
	}
	f.acknowledged(t, env, "uid-2")
	f.finish(t, finishing{env: env, operation: op2, transition: ports.DeliveryTransitionSucceeded})

	for _, back := range []string{"NULL", "1"} {
		_, err = f.admin.Exec(context.Background(), `UPDATE delivery_environments SET active_revision = `+back+` WHERE environment_uid = $1`, env.UID)
		if pgCode(err) != "23514" {
			t.Fatalf("moving the ACTIVE pointer from 2 to %s: %v, want a check violation", back, err)
		}
	}
}

// The terminal event's identity: the key fits the schema for every transition, a repetition
// with the same transition and reason code writes nothing and returns the recorded event,
// another transition or code is an integrity error that changes nothing, and two finishes of
// one operation at once write one event.
func TestTerminalEventIdentityFitsSchemaAndDeduplicates(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-ident", "cell-0")

	for _, tr := range ports.DeliveryTransitions {
		key := "delivery/" + uuid.NewString() + "/" + uuid.NewString() + "/" + string(tr)
		if len(key) > 200 {
			t.Fatalf("the key of %s is %d characters, above the 200 platform_events takes", tr, len(key))
		}
	}

	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	first := f.finish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionFailed,
		reasonCode: events.FailureDelivery, reason: "the cell refused the release"})

	outcome, id, err := f.tryFinish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionFailed,
		reasonCode: events.FailureDelivery, reason: "said again in other words"})
	if err != nil || outcome != "replayed" || id != first {
		t.Fatalf("the same failure again: %s %d %v, want replayed %d", outcome, id, err, first)
	}
	for _, other := range []finishing{
		{env: env, operation: op, transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureCellCapacity},
		{env: env, operation: op, transition: ports.DeliveryTransitionCancelled, reasonCode: events.FailureCancelledByUser},
		{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded},
	} {
		if _, _, err := f.tryFinish(t, other); pgCode(err) != "LD031" {
			t.Fatalf("finishing as %s (%s) after a failure: %v, want LD031", other.transition, other.reasonCode, err)
		}
	}
	if evs := f.events(t, env, op); len(evs) != 1 || evs[0].Payload["reason"] != "the cell refused the release" {
		t.Fatalf("events %+v, want the first failure alone", evs)
	}
	// The console drains the event and may remove it; a repetition still returns its ID.
	if _, err := f.admin.Exec(context.Background(), `DELETE FROM platform_events WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	outcome, id, err = f.tryFinish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionFailed,
		reasonCode: events.FailureDelivery})
	if err != nil || outcome != "replayed" || id != first {
		t.Fatalf("the same failure after the event was drained: %s %d %v, want replayed %d", outcome, id, err, first)
	}
	if state, code := f.operationState(t, env, op); state != "failed" || code != string(events.FailureDelivery) {
		t.Fatalf("operation %s (%s) after the collisions", state, code)
	}

	// Two finishes at once: the first holds the environment's row, the second waits behind
	// it and then reads the recorded end.
	op2 := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op2, "v2"))
	holder := f.beginOwner(t)
	fin := finishing{env: env, operation: op2, transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureProgressDeadline}
	if outcome, _, err := finishIn(context.Background(), holder, fin); err != nil || outcome != "finished" {
		t.Fatalf("first finish: %s %v", outcome, err)
	}
	var holderPID int32
	if err := holder.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var second string
	var secondErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		second, _, secondErr = f.tryFinish(t, fin)
	}()
	f.waitBlockedCount(t, holderPID, 1)
	if err := holder.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if secondErr != nil || second != "replayed" {
		t.Fatalf("the concurrent finish: %s %v, want replayed", second, secondErr)
	}
	if evs := f.events(t, env, op2); len(evs) != 1 {
		t.Fatalf("two concurrent finishes wrote %d events", len(evs))
	}

	// A success and a failure at once: the one behind is refused, and one event is written.
	op3 := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op3, "v3"))
	f.acknowledged(t, env, "uid-3")
	winner := f.beginOwner(t)
	if outcome, _, err := finishIn(context.Background(), winner, finishing{env: env, operation: op3, transition: ports.DeliveryTransitionSucceeded}); err != nil || outcome != "finished" {
		t.Fatalf("the success: %s %v", outcome, err)
	}
	if err := winner.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	var loserErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, loserErr = f.tryFinish(t, finishing{env: env, operation: op3, transition: ports.DeliveryTransitionFailed,
			reasonCode: events.FailureProgressDeadline})
	}()
	f.waitBlockedCount(t, holderPID, 1)
	if err := winner.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if pgCode(loserErr) != "LD031" {
		t.Fatalf("a failure behind a success: %v, want LD031", loserErr)
	}
	if evs := f.events(t, env, op3); len(evs) != 1 || evs[0].Type != "deploy.succeeded" {
		t.Fatalf("events %+v, want the success alone", evs)
	}
}

// A terminal transition rolled back after it wrote its event writes nothing: no event, no
// pointer, the operation still in flight. The same transition after the recovery writes one.
func TestActivationRollbackEmitsNoExternalSuccess(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-rb", "cell-0")
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	f.acknowledged(t, env, "uid-1")

	tx := f.beginOwner(t)
	fin := finishing{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded}
	if outcome, _, err := finishIn(context.Background(), tx, fin); err != nil || outcome != "finished" {
		t.Fatalf("finish: %s %v", outcome, err)
	}
	// The caller's next step fails, after the event is written and before the commit.
	if _, err := tx.Exec(context.Background(), `SELECT 1/0`); err == nil {
		t.Fatal("the injected failure did not fail")
	}
	_ = tx.Rollback(context.Background())

	if evs := f.events(t, env, op); len(evs) != 0 {
		t.Fatalf("a rolled back success left %+v for the console to drain", evs)
	}
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("a rolled back success left the ACTIVE pointer at %d", *got)
	}
	if got := f.inflightOperation(t, env); got != op {
		t.Fatalf("in flight after the rollback: %q, want %s", got, op)
	}
	f.finish(t, fin)
	if outcome, _, err := f.tryFinish(t, fin); err != nil || outcome != "replayed" {
		t.Fatalf("the success again: %s %v", outcome, err)
	}
	if evs := f.events(t, env, op); len(evs) != 1 {
		t.Fatalf("%d events after the recovery and a repetition, want one", len(evs))
	}
}

// Starting operations: the same request again returns its revision, the same ID with another
// release or source is a conflict, a second operation while one is in flight is refused
// until the first ends, and a promote names its source.
func TestDeliveryOperationStartIsIdempotentAndOneAtATime(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	source := f.environment(t, doutTenant, "op-start-src", "cell-0")
	env := f.environment(t, doutTenant, "op-start", "cell-0")

	op := uuid.NewString()
	in := operationRequest(env, ports.DeliveryOperationDeploy, op, "v1")
	rev := f.beginOp(t, in)
	if again := f.beginOp(t, in); !again.Replayed || again.Revision != rev.Revision {
		t.Fatalf("the same request again: %+v, want revision %d replayed", again, rev.Revision)
	}
	otherRelease := in
	otherRelease.ReleaseID = "rel-other"
	if _, err := f.tryBegin(t, otherRelease); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("the same ID with another release: %v, want a conflict", err)
	}
	otherDigest := in
	otherDigest.RequestDigest = store.SnapshotDigest([]byte("another request"))
	if _, err := f.tryBegin(t, otherDigest); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("the same ID with another request digest: %v, want a conflict", err)
	}
	otherContent := operationRequest(env, ports.DeliveryOperationDeploy, op, "v1-changed")
	if _, err := f.tryBegin(t, otherContent); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("the same ID with another content: %v, want a conflict", err)
	}
	for _, kind := range []ports.DeliveryOperationKind{ports.DeliveryOperationDeploy, ports.DeliveryOperationRollback} {
		if _, err := f.tryBegin(t, operationRequest(env, kind, uuid.NewString(), "second-"+string(kind))); !errors.Is(err, ports.ErrDeliveryOperationInFlight) {
			t.Fatalf("a %s while a deploy is in flight: %v, want ErrDeliveryOperationInFlight", kind, err)
		}
	}
	f.finish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureHealthProbe})
	// The ended operation's request again still returns its revision, and starts nothing.
	if again := f.beginOp(t, in); !again.Replayed || again.Revision != rev.Revision {
		t.Fatalf("the ended request again: %+v", again)
	}
	if got := f.inflightOperation(t, env); got != "" {
		t.Fatalf("replaying an ended operation put %s in flight", got)
	}

	noSource := operationRequest(env, ports.DeliveryOperationPromote, uuid.NewString(), "promote-no-source")
	if _, err := f.tryBegin(t, noSource); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("a promote without a source: %v", err)
	}
	withSource := operationRequest(env, ports.DeliveryOperationDeploy, uuid.NewString(), "deploy-with-source")
	withSource.SourceEnvironmentUID = source.UID
	if _, err := f.tryBegin(t, withSource); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("a deploy with a source: %v", err)
	}
	foreign := f.environment(t, doutOther, "op-start-foreign", "cell-0")
	promote := operationRequest(env, ports.DeliveryOperationPromote, uuid.NewString(), "promote-foreign")
	promote.SourceEnvironmentUID = foreign.UID
	if _, err := f.tryBegin(t, promote); !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("a promote from another tenant's environment: %v, want ErrDeliveryEnvironmentNotFound", err)
	}
	if got := f.inflightOperation(t, env); got != "" {
		t.Fatalf("a refused promote left %s in flight", got)
	}

	// A promote replayed from another source is another request.
	source2 := f.environment(t, doutTenant, "op-start-src2", "cell-0")
	promoteOp := uuid.NewString()
	fromSource := operationRequest(env, ports.DeliveryOperationPromote, promoteOp, "promote")
	fromSource.SourceEnvironmentUID = source.UID
	f.beginOp(t, fromSource)
	fromOther := fromSource
	fromOther.SourceEnvironmentUID = source2.UID
	if _, err := f.tryBegin(t, fromOther); !errors.Is(err, ports.ErrDeliveryOperationConflict) {
		t.Fatalf("the same promote from another source: %v, want a conflict", err)
	}
}

// Two operations started at once in one environment: one records its revision and the other
// waits for the environment's row, then is refused while the first is in flight. A finish
// holding the row makes a new start wait, and the start goes through once the finish commits.
func TestDeliveryOperationsOfOneEnvironmentSerialize(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-race", "cell-0")

	tx, pid := f.begin(t, doutTenant)
	first := uuid.NewString()
	if _, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, first, "a"))); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var secondErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, secondErr = f.tryBegin(t, operationRequest(env, ports.DeliveryOperationRollback, uuid.NewString(), "b"))
	}()
	f.waitBlockedCount(t, pid, 1)
	if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if !errors.Is(secondErr, ports.ErrDeliveryOperationInFlight) {
		t.Fatalf("the second start: %v, want ErrDeliveryOperationInFlight", secondErr)
	}

	holder := f.beginOwner(t)
	if _, _, err := finishIn(context.Background(), holder, finishing{env: env, operation: first,
		transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureHealthProbe}); err != nil {
		t.Fatal(err)
	}
	var holderPID int32
	if err := holder.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	next := uuid.NewString()
	var nextErr error
	var nextRev ports.DeliveryRevision
	wg.Add(1)
	go func() {
		defer wg.Done()
		nextRev, nextErr = f.tryBegin(t, operationRequest(env, ports.DeliveryOperationRollback, next, "c"))
	}()
	f.waitBlockedCount(t, holderPID, 1)
	if err := holder.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if nextErr != nil || nextRev.Revision != 2 {
		t.Fatalf("the start after the finish: %+v %v, want revision 2", nextRev, nextErr)
	}
	if got := f.inflightOperation(t, env); got != next {
		t.Fatalf("in flight %q, want %s", got, next)
	}
}

// Every code of events.FailureReason is one the schema takes for its transition and for no
// other: CANCELLED_BY_USER ends a cancellation, SUPERSEDED a supersession, every other code a
// failure, and a success takes none. A code added in Go without a migration is refused here.
func TestDeliveryReasonCodesMatchTheSchema(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-codes", "cell-0")
	transitionOf := func(code events.FailureReason) ports.DeliveryTransition {
		switch code {
		case events.FailureCancelledByUser, events.FailureEnvironmentDeleted:
			return ports.DeliveryTransitionCancelled
		case events.FailureSuperseded:
			return ports.DeliveryTransitionSuperseded
		}
		return ports.DeliveryTransitionFailed
	}
	for _, code := range events.FailureReasons {
		fits := map[ports.DeliveryTransition]bool{}
		for _, tr := range ports.DeliveryTransitions {
			var ok bool
			if err := f.admin.QueryRow(context.Background(), `SELECT delivery_reason_code_fits($1, $2)`, string(tr), string(code)).Scan(&ok); err != nil {
				t.Fatal(err)
			}
			fits[tr] = ok
		}
		for _, tr := range ports.DeliveryTransitions {
			if want := tr == transitionOf(code); fits[tr] != want {
				t.Errorf("the schema takes %s for %s: %v, want %v", code, tr, fits[tr], want)
			}
		}
		if tr := transitionOf(code); tr != ports.DeliveryTransitionSuperseded {
			op := uuid.NewString()
			f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "code-"+string(code)))
			for _, other := range []ports.DeliveryTransition{ports.DeliveryTransitionSucceeded, ports.DeliveryTransitionFailed, ports.DeliveryTransitionCancelled} {
				if other == tr {
					continue
				}
				if _, _, err := f.tryFinish(t, finishing{env: env, operation: op, transition: other, reasonCode: code}); pgCode(err) != "LD006" {
					t.Fatalf("%s with %s's code %s: %v, want LD006", other, tr, code, err)
				}
			}
			f.finish(t, finishing{env: env, operation: op, transition: tr, reasonCode: code})
		}
	}
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "no-code"))
	for _, bad := range []finishing{
		{transition: ports.DeliveryTransitionFailed},
		{transition: ports.DeliveryTransitionFailed, reasonCode: "NOT_A_CODE"},
		{transition: ports.DeliveryTransitionFailed, reasonCode: "health_probe_failed"},
		{transition: ports.DeliveryTransitionSucceeded, reasonCode: events.FailureHealthProbe},
		{transition: ports.DeliveryTransitionSucceeded, reason: "component stalled"},
		{transition: ports.DeliveryTransitionSuperseded, reasonCode: events.FailureSuperseded},
	} {
		bad.env, bad.operation = env, op
		if _, _, err := f.tryFinish(t, bad); pgCode(err) != "LD006" {
			t.Fatalf("finishing as %s with %q and reason %q: %v, want LD006", bad.transition, bad.reasonCode, bad.reason, err)
		}
	}
	if _, _, err := f.tryFinish(t, finishing{env: env, operation: uuid.NewString(), transition: ports.DeliveryTransitionFailed,
		reasonCode: events.FailureHealthProbe}); pgCode(err) != "LD030" {
		t.Fatalf("finishing an unknown operation: %v, want LD030", err)
	}
}

// No serving role ends an operation: the request role and the worker are refused
// delivery_finish_operation itself.
func TestNoServingRoleFinishesAnOperation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-roles", "cell-0")
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	call := `SELECT * FROM delivery_finish_operation($1, $2::uuid, $3::uuid, 1, 'failed', 'HEALTH_PROBE_FAILED', '')`
	if _, err := f.request.Exec(asTenant(doutTenant), call, doutTenant, env.UID, op); pgCode(err) != "42501" {
		t.Fatalf("the request role: %v, want 42501", err)
	}
	if _, err := f.worker.Exec(context.Background(), call, doutTenant, env.UID, op); pgCode(err) != "42501" {
		t.Fatalf("the worker: %v, want 42501", err)
	}
	if got := f.inflightOperation(t, env); got != op {
		t.Fatalf("in flight %q after the refusals", got)
	}
}

// An operation recorded here ends only through its terminal transition: a settlement is
// refused and changes nothing. A finish reads the environment's row under its lock: when
// another writer took the operation out of flight (the schema's owner, standing for any
// function that would), the finish is LD004, also when it waited behind that writer, and it
// writes no event.
func TestDeliveryFinishReadsTheEnvironmentUnderItsLock(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-settled", "cell-0")

	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	if err := f.trySettle(t, doutTenant, env, op); !errors.Is(err, ports.ErrDeliveryOperationEndsByTerminal) {
		t.Fatalf("settling an operation: %v, want ErrDeliveryOperationEndsByTerminal", err)
	}
	if got := f.inflightOperation(t, env); got != op {
		t.Fatalf("in flight %q after a refused settlement, want %s", got, op)
	}

	takeOut := `UPDATE delivery_environments SET inflight_operation_id = NULL, inflight_operation_kind = NULL WHERE environment_uid = $1`
	if _, err := f.admin.Exec(context.Background(), takeOut, env.UID); err != nil {
		t.Fatal(err)
	}
	fail := finishing{env: env, operation: op, transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureHealthProbe}
	if _, _, err := f.tryFinish(t, fail); pgCode(err) != "LD004" {
		t.Fatalf("finishing an operation out of flight: %v, want LD004", err)
	}
	if _, err := f.admin.Exec(context.Background(), `UPDATE delivery_environments SET inflight_operation_id = $2, inflight_operation_kind = 'deploy' WHERE environment_uid = $1`, env.UID, op); err != nil {
		t.Fatal(err)
	}

	holder, pid := f.beginAdmin(t)
	if _, err := holder.Exec(context.Background(), takeOut, env.UID); err != nil {
		t.Fatal(err)
	}
	var finishErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, finishErr = f.tryFinish(t, fail)
	}()
	f.waitBlockedCount(t, pid, 1)
	if err := holder.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-done
	if pgCode(finishErr) != "LD004" {
		t.Fatalf("a finish behind the writer: %v, want LD004", finishErr)
	}
	if evs := f.events(t, env, op); len(evs) != 0 {
		t.Fatalf("a refused finish wrote %+v", evs)
	}
	if state, _ := f.operationState(t, env, op); state != "in_flight" {
		t.Fatalf("a refused finish ended the operation as %s", state)
	}
}

// A finish of an operation whose start has not committed waits for the environment's row:
// it ends the operation once the start commits, and finds no operation (LD030) when the
// start rolls back.
func TestDeliveryFinishWaitsForAnUncommittedStart(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-uncommitted", "cell-0")
	for i, commit := range []bool{false, true} {
		op := uuid.NewString()
		tx, pid := f.begin(t, doutTenant)
		rev, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, op, fmt.Sprintf("v%d", i))))
		if err != nil {
			t.Fatal(err)
		}
		var outcome string
		var finishErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			outcome, _, finishErr = f.tryFinish(t, finishing{env: env, operation: op, revision: rev.Revision,
				transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureDelivery})
		}()
		f.waitBlockedCount(t, pid, 1)
		if commit {
			err = tx.Tx.Commit(asTenant(doutTenant))
		} else {
			err = tx.Tx.Rollback(asTenant(doutTenant))
		}
		if err != nil {
			t.Fatal(err)
		}
		<-done
		switch {
		case commit && (finishErr != nil || outcome != "finished"):
			t.Fatalf("a finish behind a committed start: %s %v, want finished", outcome, finishErr)
		case !commit && pgCode(finishErr) != "LD030":
			t.Fatalf("a finish behind a rolled back start: %v, want LD030", finishErr)
		}
	}
}

// A settlement waits for an uncommitted start of the same operation, and refuses it once the
// start commits: it reads the operation under the environment's lock.
func TestDeliverySettlementWaitsForTheStartItRefuses(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-settle-race", "cell-0")
	op := uuid.NewString()
	tx, pid := f.begin(t, doutTenant)
	if _, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))); err != nil {
		t.Fatal(err)
	}
	var settleErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		settleErr = f.trySettle(t, doutTenant, env, op)
	}()
	f.waitBlockedCount(t, pid, 1)
	if err := tx.Tx.Commit(asTenant(doutTenant)); err != nil {
		t.Fatal(err)
	}
	<-done
	if !errors.Is(settleErr, ports.ErrDeliveryOperationEndsByTerminal) {
		t.Fatalf("a settlement behind the start: %v, want ErrDeliveryOperationEndsByTerminal", settleErr)
	}
	if got := f.inflightOperation(t, env); got != op {
		t.Fatalf("in flight %q, want %s", got, op)
	}
}

// A promote takes its release from another environment: naming its own is refused before
// any statement, and the caller's transaction goes on.
func TestDeliveryPromoteFromItselfIsRefusedBeforeTheDatabase(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-self-promote", "cell-0")
	in := operationRequest(env, ports.DeliveryOperationPromote, uuid.NewString(), "self")
	in.SourceEnvironmentUID = env.UID
	tx, _ := f.begin(t, doutTenant)
	if _, err := f.outbox.BeginOperation(asTenant(doutTenant), tx, in); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
		t.Fatalf("a promote from itself: %v, want ErrDeliveryInvalidRequest", err)
	}
	if _, err := tx.Tx.Exec(asTenant(doutTenant), `SELECT 1`); err != nil {
		t.Fatalf("the caller's transaction after the refusal: %v", err)
	}
}

// The rollback of 000106 runs as the schema's owner, with no tenant scope, and still sees
// every operation and pointer: with one recorded it refuses (55000) and loses nothing.
func TestDeliveryOperationsRollbackRefusesWhileOperationsExist(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-down", "cell-0")
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	f.acknowledged(t, env, "uid-1")
	f.finish(t, finishing{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded})

	tx, err := f.owner(t).Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var scope string
	if err := tx.QueryRow(context.Background(), `SELECT COALESCE(current_setting('app.tenant_id', true), '')`).Scan(&scope); err != nil || scope != "" {
		t.Fatalf("the owner's transaction has the tenant scope %q (%v), want none", scope, err)
	}
	_, err = tx.Exec(context.Background(), migrationStatements(t, "000106_delivery_operations.down.sql"))
	if pgCode(err) != "55000" {
		t.Fatalf("the rollback with an operation recorded: %v, want 55000", err)
	}
	_ = tx.Rollback(context.Background())
	if state, _ := f.operationState(t, env, op); state != "succeeded" {
		t.Fatalf("the operation after the refused rollback: %s", state)
	}
	if got := f.activeRevision(t, env); got == nil || *got != 1 {
		t.Fatalf("the ACTIVE pointer after the refused rollback: %v", got)
	}
}

// An operation in flight when the database is restored ends neither way until recovery ends:
// its success would move the ACTIVE pointer and its failure would write a terminal event, both
// decisions the restore stops (LD020). It stays in flight, with the pointer and the events as
// the restore left them, and a settlement of it is refused for the same reason.
func TestRestoreStopsTheTerminalTransitionsOfAnOperation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "finish-after-restore", "cell-0")
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	f.acknowledged(t, env, "uid-1")
	f.restore(t, true)

	for _, fin := range []finishing{
		{env: env, operation: op, transition: ports.DeliveryTransitionSucceeded},
		{env: env, operation: op, transition: ports.DeliveryTransitionFailed, reasonCode: events.FailureHealthProbe, reason: "probe"},
		{env: env, operation: op, transition: ports.DeliveryTransitionCancelled, reasonCode: events.FailureCancelledByUser, reason: "user"},
	} {
		if _, _, err := f.tryFinish(t, fin); pgCode(err) != "LD020" {
			t.Fatalf("%s after the restore: err = %v, want LD020", fin.transition, err)
		}
	}
	if err := f.trySettle(t, doutTenant, env, op); !errors.Is(err, ports.ErrDeliveryEnvironmentRecovering) {
		t.Fatalf("settlement after the restore = %v, want ErrDeliveryEnvironmentRecovering", err)
	}
	if state, _ := f.operationState(t, env, op); state != "in_flight" {
		t.Fatalf("operation state = %q, want in_flight", state)
	}
	if got := f.inflightOperation(t, env); got != op {
		t.Fatalf("operation in flight = %q, want %s", got, op)
	}
	if got := f.activeRevision(t, env); got != nil {
		t.Fatalf("ACTIVE pointer = %v, want none", *got)
	}
	if got := f.events(t, env, op); len(got) != 0 {
		t.Fatalf("terminal events = %+v, want none", got)
	}
}

// The rollback of 000106 gives back the settlement of 000104, restore fence included: an
// environment that left Serving still settles no operation once the operations are gone.
func TestDeliveryOperationsRollbackKeepsTheRestoreFence(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-down-fence", "cell-0")
	in := deliveryRequest(doutTenant, env, uuid.NewString(), "a")
	f.record(t, doutTenant, in)

	ctx := context.Background()
	tx, err := f.owner(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, down := range migrationsDownAbove(t, 106) {
		if _, err := tx.Exec(ctx, migrationStatements(t, down)); err != nil {
			t.Fatalf("roll back %s: %v", down, err)
		}
	}
	if _, err := tx.Exec(ctx, migrationStatements(t, "000106_delivery_operations.down.sql")); err != nil {
		t.Fatalf("the rollback with no operation recorded: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, doutTenant); err != nil {
		t.Fatal(err)
	}
	if tag, err := tx.Exec(ctx, `UPDATE delivery_environments SET recovery_mode = 'recovering' WHERE environment_uid = $1`, env.UID); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("leave Serving: %v (%d rows)", err, tag.RowsAffected())
	}
	_, err = tx.Exec(ctx, `SELECT delivery_settle_operation($1, $2, $3)`, doutTenant, env.UID, in.OperationID)
	if pgCode(err) != "LD020" {
		t.Fatalf("settlement of a recovering environment after the rollback: %v, want LD020", err)
	}
}

// The worker sees every tenant's operations. A settlement it sends under another tenant
// finds no environment and answers as 000104 did, not in flight (LD004), rather than
// reading the operation of a tenant it did not name.
func TestDeliverySettlementUnderAnotherTenantFindsNoOperation(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "settle-other-tenant", "cell-0")
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	_, err := f.worker.Exec(context.Background(), `SELECT delivery_settle_operation($1, $2, $3)`, doutOther, env.UID, op)
	if pgCode(err) != "LD004" {
		t.Fatalf("settlement under %s: %v, want LD004", doutOther, err)
	}
	if got := f.inflightOperation(t, env); got != op {
		t.Fatalf("operation in flight = %q, want %s", got, op)
	}
}

// A background path starts an operation on the worker pool, as it records a revision
// there: the start runs across tenants and records the operation under the tenant named.
func TestDeliveryOperationStartsOnTheWorkerPool(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-worker", "cell-0")
	op := uuid.NewString()
	tx, _ := f.beginWorker(t)
	rev, err := f.dispatch.BeginOperation(context.Background(), &db.PgxTxAdapter{Tx: tx}, f.withRelease(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1")))
	if err != nil {
		t.Fatalf("begin on the worker pool: %v", err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rev.Revision != 1 {
		t.Fatalf("revision = %d, want 1", rev.Revision)
	}
	if state, _ := f.operationState(t, env, op); state != "in_flight" {
		t.Fatalf("operation state = %q, want in_flight", state)
	}
}

// The rollback reads under READ COMMITTED only, as 000104's does: a snapshot taken before
// its locks would miss an operation committed while it waited, and the drop would lose it.
func TestDeliveryOperationsRollbackRefusesAnOlderSnapshot(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "op-down-snapshot", "cell-0")
	ctx := context.Background()
	tx, err := f.owner(t).BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	op := uuid.NewString()
	f.beginOp(t, operationRequest(env, ports.DeliveryOperationDeploy, op, "v1"))
	_, err = tx.Exec(ctx, migrationStatements(t, "000106_delivery_operations.down.sql"))
	if pgCode(err) != "55000" {
		t.Fatalf("the rollback under an older snapshot: %v, want 55000", err)
	}
	_ = tx.Rollback(ctx)
	if state, _ := f.operationState(t, env, op); state != "in_flight" {
		t.Fatalf("the operation after the refused rollback: %q", state)
	}
}
