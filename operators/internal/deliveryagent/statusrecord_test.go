// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/uuid"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
)

func statusRecords() deliveryagent.StatusRecords {
	return deliveryagent.StatusRecords{Reader: agent, Writer: agent, Namespace: celltest.PlatformNamespace, CellID: cellID}
}

func readRecord(t *testing.T, envUID string) *loopruntimev1.EnvironmentStatusRecord {
	t.Helper()
	rec, err := statusRecords().Read(context.Background(), envUID)
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil {
		t.Fatalf("environment %s has no status record", envUID)
	}
	return rec
}

func reserve(t *testing.T, envUID string, read *loopruntimev1.EnvironmentStatusRecord) deliveryagent.Reservation {
	t.Helper()
	r, err := statusRecords().Reserve(context.Background(), envUID, read)
	if err != nil {
		t.Fatalf("reserve on environment %s: %v", envUID, err)
	}
	return r
}

// The agent that lost its lease and its successor read the record at the same
// version, and both reserve from that read (StatusEmission Reserve with
// CheckConditional): one lands, the other is refused and nothing is reserved twice.
// The same holds for two creations where neither read a record.
func TestStatusReservationIsConditional(t *testing.T) {
	ctx := context.Background()
	env := string(uuid.NewUUID())
	records := statusRecords()

	first := reserve(t, env, nil)
	if first.Seq != 1 || first.RecordUID == "" {
		t.Fatalf("first reservation %+v, want sequence 1 under a record UID", first)
	}
	if _, err := records.Reserve(ctx, env, nil); !errors.Is(err, deliveryagent.ErrRecordContended) {
		t.Fatalf("a second creation where the record exists: %v, want ErrRecordContended", err)
	}

	read := readRecord(t, env)
	second := reserve(t, env, read)
	if second.Seq != 2 || second.RecordUID != first.RecordUID {
		t.Fatalf("reservation from the first read %+v, want sequence 2 under %s", second, first.RecordUID)
	}
	if r, err := records.Reserve(ctx, env, read); !errors.Is(err, deliveryagent.ErrRecordContended) {
		t.Fatalf("a reservation from the same read: %+v, %v, want ErrRecordContended", r, err)
	}
	if got := readRecord(t, env).Spec.Sequence; got != 2 {
		t.Fatalf("record holds sequence %d after two reservations from one read, want 2", got)
	}
}

// Someone deletes the record and the agent creates another (StatusEmission
// DeleteRecord, CreateRecord): a reservation from a read of the old record lands on
// neither, even when the new record's resourceVersion is the one read. The new record
// starts at 1 under its own UID, which the API binds.
func TestStatusReservationRefusesARecreatedRecord(t *testing.T) {
	ctx := context.Background()
	env := string(uuid.NewUUID())
	records := statusRecords()

	reserve(t, env, nil)
	old := readRecord(t, env)
	if err := cell.Admin.Delete(ctx, old.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if r, err := records.Reserve(ctx, env, old); !errors.Is(err, deliveryagent.ErrRecordContended) {
		t.Fatalf("reservation on a deleted record: %+v, %v, want ErrRecordContended", r, err)
	}

	created := reserve(t, env, nil)
	if created.Seq != 1 || created.RecordUID == old.UID {
		t.Fatalf("new record %+v, want sequence 1 under a UID other than %s", created, old.UID)
	}
	current := readRecord(t, env)
	stale := old.DeepCopy()
	stale.ResourceVersion = current.ResourceVersion
	if r, err := records.Reserve(ctx, env, stale); !errors.Is(err, deliveryagent.ErrRecordContended) {
		t.Fatalf("reservation from a read of the old record carrying the new one's resourceVersion: %+v, %v, want ErrRecordContended", r, err)
	}
	if got := readRecord(t, env); got.Spec.Sequence != 1 || got.UID != created.RecordUID {
		t.Fatalf("new record holds %d under %s, want 1 under %s", got.Spec.Sequence, got.UID, created.RecordUID)
	}
}

// The record's schema keeps its count from going back and its environment and cell
// from changing, whoever writes it.
func TestStatusRecordSequenceNeverGoesBack(t *testing.T) {
	ctx := context.Background()
	env := string(uuid.NewUUID())
	reserve(t, env, nil)
	reserve(t, env, readRecord(t, env))

	refused := func(what, message string, change func(*loopruntimev1.EnvironmentStatusRecord)) {
		t.Helper()
		rec := readRecord(t, env)
		change(rec)
		err := cell.Admin.Update(ctx, rec)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), message) {
			t.Errorf("%s: %v, want a refusal saying %q", what, err, message)
		}
	}
	refused("lower the sequence", "sequence never goes back", func(r *loopruntimev1.EnvironmentStatusRecord) { r.Spec.Sequence = 1 })
	refused("move the record to another environment", "environmentUID and cellID are immutable", func(r *loopruntimev1.EnvironmentStatusRecord) { r.Spec.EnvironmentUID = "other" })
	refused("move the record to another cell", "environmentUID and cellID are immutable", func(r *loopruntimev1.EnvironmentStatusRecord) { r.Spec.CellID = "cell-9" })

	zero := &loopruntimev1.EnvironmentStatusRecord{}
	zero.Namespace, zero.Name = celltest.PlatformNamespace, string(uuid.NewUUID())
	zero.Spec = loopruntimev1.EnvironmentStatusRecordSpec{EnvironmentUID: zero.Name, CellID: cellID}
	if err := cell.Admin.Create(ctx, zero); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.sequence") {
		t.Errorf("create a record at sequence 0: %v, want a refusal naming spec.sequence", err)
	}
}
