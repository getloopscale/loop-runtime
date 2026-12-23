// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

	misnamed := &loopruntimev1.EnvironmentStatusRecord{}
	misnamed.Namespace, misnamed.Name = celltest.PlatformNamespace, string(uuid.NewUUID())
	misnamed.Spec = loopruntimev1.EnvironmentStatusRecordSpec{EnvironmentUID: env, CellID: cellID, Sequence: 1}
	if err := cell.Admin.Create(ctx, misnamed); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "a status record is named by its environmentUID") {
		t.Errorf("create a record named after another environment: %v, want a refusal saying it is named by its environmentUID", err)
	}

	zero := &loopruntimev1.EnvironmentStatusRecord{}
	zero.Namespace, zero.Name = celltest.PlatformNamespace, string(uuid.NewUUID())
	zero.Spec = loopruntimev1.EnvironmentStatusRecordSpec{EnvironmentUID: zero.Name, CellID: cellID}
	if err := cell.Admin.Create(ctx, zero); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.sequence") {
		t.Errorf("create a record at sequence 0: %v, want a refusal naming spec.sequence", err)
	}
}

// sequenceOf reads the record as the platform does, whoever it belongs to.
func sequenceOf(t *testing.T, ns, name string) int64 {
	t.Helper()
	rec := &loopruntimev1.EnvironmentStatusRecord{}
	if err := cell.Admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, rec); err != nil {
		t.Fatal(err)
	}
	return rec.Spec.Sequence
}

// A reservation lands only on the record of the environment asked for, in this
// cell: the UID and resourceVersion say which object a write lands on, not whose it
// is. A record of another environment, of another cell or in another namespace is
// ErrRecordForeign, and nothing is reserved on it.
func TestStatusReservationRefusesAnotherEnvironmentsRecord(t *testing.T) {
	ctx := context.Background()
	records := statusRecords()
	envA, envB := string(uuid.NewUUID()), string(uuid.NewUUID())
	reserve(t, envA, nil)
	reserve(t, envB, nil)
	readA, readB := readRecord(t, envA), readRecord(t, envB)

	foreign := func(what string, env string, read *loopruntimev1.EnvironmentStatusRecord) {
		t.Helper()
		if r, err := records.Reserve(ctx, env, read); !errors.Is(err, deliveryagent.ErrRecordForeign) {
			t.Errorf("%s: %+v, %v, want ErrRecordForeign", what, r, err)
		}
	}
	foreign("reserve for A on the record read for B", envA, readB)
	renamed := readA.DeepCopy()
	renamed.Name = envB
	foreign("reserve for A on a record named after B", envA, renamed)
	recounted := readA.DeepCopy()
	recounted.Spec.EnvironmentUID = envB
	foreign("reserve for A on a record that counts for B", envA, recounted)
	if a, b := sequenceOf(t, celltest.PlatformNamespace, envA), sequenceOf(t, celltest.PlatformNamespace, envB); a != 1 || b != 1 {
		t.Errorf("records hold %d and %d after refused reservations, want 1 and 1", a, b)
	}

	envC := string(uuid.NewUUID())
	other := &loopruntimev1.EnvironmentStatusRecord{
		ObjectMeta: metav1.ObjectMeta{Namespace: celltest.PlatformNamespace, Name: envC},
		Spec:       loopruntimev1.EnvironmentStatusRecordSpec{EnvironmentUID: envC, CellID: "cell-9", Sequence: 1},
	}
	if err := cell.Admin.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	if rec, err := records.Read(ctx, envC); !errors.Is(err, deliveryagent.ErrRecordForeign) {
		t.Errorf("read a record of another cell: %+v, %v, want ErrRecordForeign", rec, err)
	}
	foreign("reserve on a record of another cell", envC, other)
	if got := sequenceOf(t, celltest.PlatformNamespace, envC); got != 1 {
		t.Errorf("the other cell's record holds %d, want 1", got)
	}

	envD := string(uuid.NewUUID())
	elsewhere := &loopruntimev1.EnvironmentStatusRecord{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: envD},
		Spec:       loopruntimev1.EnvironmentStatusRecordSpec{EnvironmentUID: envD, CellID: cellID, Sequence: 1},
	}
	if err := cell.Admin.Create(ctx, elsewhere); err != nil {
		t.Fatal(err)
	}
	foreign("reserve on a record outside the platform namespace", envD, elsewhere)
}

// A record read without its UID or its resourceVersion cannot make a conditional
// update, so it reserves nothing.
func TestStatusReservationNeedsTheIdentityRead(t *testing.T) {
	ctx := context.Background()
	env := string(uuid.NewUUID())
	reserve(t, env, nil)
	read := readRecord(t, env)

	noUID := read.DeepCopy()
	noUID.UID = ""
	if r, err := statusRecords().Reserve(ctx, env, noUID); err == nil || !strings.Contains(err.Error(), "has no UID") {
		t.Errorf("reserve from a read with no UID: %+v, %v, want a refusal saying it has no UID", r, err)
	}
	noVersion := read.DeepCopy()
	noVersion.ResourceVersion = ""
	if r, err := statusRecords().Reserve(ctx, env, noVersion); err == nil || !strings.Contains(err.Error(), "has no resourceVersion") {
		t.Errorf("reserve from a read with no resourceVersion: %+v, %v, want a refusal saying it has no resourceVersion", r, err)
	}
	if got := sequenceOf(t, celltest.PlatformNamespace, env); got != 1 {
		t.Errorf("record holds %d, want 1", got)
	}
}

// Update forwards the agent's updates with the same hooks as its creates.
func (w *writer) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if w.before != nil {
		w.before()
	}
	err := w.Client.Update(ctx, obj, opts...)
	if w.after != nil {
		return w.after(err)
	}
	return err
}

// The write lands and its answer is lost (StatusEmission Reserve, then Abort): the
// agent gets an error and no reservation, reads again, and the next reservation is
// above the lost one, which stays a gap. Both for the creation and for an update.
func TestStatusReservationWhoseAnswerIsLostIsAGap(t *testing.T) {
	ctx := context.Background()
	env := string(uuid.NewUUID())
	errAnswer := errors.New("the connection closed after the write")
	lost := statusRecords()
	lost.Writer = &writer{Client: agent, after: func(err error) error {
		if err != nil {
			return err
		}
		return errAnswer
	}}

	if r, err := lost.Reserve(ctx, env, nil); !errors.Is(err, errAnswer) || r != (deliveryagent.Reservation{}) {
		t.Fatalf("creation whose answer is lost: %+v, %v, want no reservation and the error", r, err)
	}
	if got := readRecord(t, env).Spec.Sequence; got != 1 {
		t.Fatalf("the lost creation left %d, want 1", got)
	}
	if r := reserve(t, env, readRecord(t, env)); r.Seq != 2 {
		t.Fatalf("reservation after the lost creation %+v, want sequence 2", r)
	}

	if r, err := lost.Reserve(ctx, env, readRecord(t, env)); !errors.Is(err, errAnswer) || r != (deliveryagent.Reservation{}) {
		t.Fatalf("update whose answer is lost: %+v, %v, want no reservation and the error", r, err)
	}
	if r := reserve(t, env, readRecord(t, env)); r.Seq != 4 {
		t.Fatalf("reservation after the lost update %+v, want sequence 4 (3 is the gap)", r)
	}
}

// A deletion in both orders around the agent's work: a record being deleted is
// still its UID, so a reservation on it lands and counts under that UID; once it is
// gone the agent reads nothing and starts a new record at 1 under another UID, and
// no (record, sequence) is reserved twice.
func TestStatusReservationAroundADeletion(t *testing.T) {
	ctx := context.Background()
	env := string(uuid.NewUUID())
	first := reserve(t, env, nil)

	held := readRecord(t, env)
	held.Finalizers = []string{"test.getloopscale.com/hold"}
	if err := cell.Admin.Update(ctx, held); err != nil {
		t.Fatal(err)
	}
	if err := cell.Admin.Delete(ctx, held.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	terminating := readRecord(t, env)
	if terminating.DeletionTimestamp == nil {
		t.Fatal("the record held by a finalizer has no deletionTimestamp")
	}
	if r := reserve(t, env, terminating); r.Seq != 2 || r.RecordUID != first.RecordUID {
		t.Fatalf("reservation on the record being deleted %+v, want sequence 2 under %s", r, first.RecordUID)
	}

	release := readRecord(t, env)
	release.Finalizers = nil
	if err := cell.Admin.Update(ctx, release); err != nil {
		t.Fatal(err)
	}
	if rec, err := statusRecords().Read(ctx, env); err != nil || rec != nil {
		t.Fatalf("read after the deletion: %+v, %v, want no record", rec, err)
	}
	if r, err := statusRecords().Reserve(ctx, env, release); !errors.Is(err, deliveryagent.ErrRecordContended) {
		t.Fatalf("reservation from a read taken before the deletion completed: %+v, %v, want ErrRecordContended", r, err)
	}
	if r := reserve(t, env, nil); r.Seq != 1 || r.RecordUID == first.RecordUID {
		t.Fatalf("record created after the deletion %+v, want sequence 1 under a new UID", r)
	}
}
