package releaseapply_test

// The operator's writes of a release's status, through the barrier like its effects.

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// stalledStatus is the status of release with a Stalled condition of reason, as a write of
// the operator would set it.
func stalledStatus(release *loopruntimev1.EnvironmentRelease, reason string) loopruntimev1.EnvironmentReleaseStatus {
	st := *release.Status.DeepCopy()
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: loopruntimev1.TypeStalled, Status: metav1.ConditionTrue, Reason: reason,
		Message: "written by the status fence test", ObservedGeneration: release.Generation,
	})
	return st
}

// The fence sees the operator's writes to a status subresource in an environment's namespace
// too: a status write that names no attempt is refused, as a write of the object is, under
// any field manager, the stable one included, and with the release's finalizer in the body:
// the finalizer's exemption is for an update of the release itself.
func TestTheOperatorsStatusWritesAreFenced(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	fenced := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), barrier.WebhookName) {
			t.Errorf("the operator's %s without an attempt: %v; want the fence to refuse it", what, err)
		}
	}
	release := read(t, key)
	patch := client.MergeFrom(release.DeepCopy())
	release.Status.ObservedGeneration = release.Generation + 41
	fenced("status patch", f.operator.Status().Patch(ctx, release, patch, client.FieldOwner("not-an-attempt")))

	release = read(t, key)
	fenced("status apply under the stable manager", releaseapply.RecordStatus(ctx, f.operator, release, stalledStatus(release, "Unfenced")))

	release = read(t, key)
	patch = client.MergeFrom(release.DeepCopy())
	release.Finalizers = append(release.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer)
	release.Status.ObservedGeneration = release.Generation + 42
	fenced("status patch that carries the finalizer", f.operator.Status().Patch(ctx, release, patch, client.FieldOwner(releaseapply.FieldManagerFinalizer)))

	if got := read(t, key); got.Status.ObservedGeneration != 0 || meta.FindStatusCondition(got.Status.Conditions, loopruntimev1.TypeStalled) != nil {
		t.Errorf("status %+v after the refused writes, want it untouched", got.Status)
	}
}

// Applier.RecordStatus writes the status as an attempt of the barrier: the record ends it,
// and the fields rest with the operator's stable status manager, with no entry of an attempt
// left on the release.
func TestTheStatusIsWrittenAsAnAttempt(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	release := read(t, key)
	if err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "Fenced")); err != nil {
		t.Fatalf("RecordStatus through the barrier: %v", err)
	}
	got := read(t, key)
	if c := meta.FindStatusCondition(got.Status.Conditions, loopruntimev1.TypeStalled); c == nil || c.Reason != "Fenced" {
		t.Fatalf("conditions %+v, want the Stalled condition the write set", got.Status.Conditions)
	}
	if open := f.pending(t); len(open) != 0 {
		t.Errorf("attempts %v open after the status write, want none", open)
	}
	stable := false
	attemptPrefix := strings.TrimSuffix(barrier.FieldManager(1, "x"), "1/x")
	for _, e := range got.ManagedFields {
		if strings.HasPrefix(e.Manager, attemptPrefix) {
			t.Errorf("entry of attempt manager %q (%s %q) left on the release, want it handed back", e.Manager, e.Operation, e.Subresource)
		}
		if e.Manager == releaseapply.FieldManagerStatus && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == "status" {
			stable = true
		}
	}
	if !stable {
		t.Errorf("no Apply entry of %s on the status in %+v", releaseapply.FieldManagerStatus, got.ManagedFields)
	}

	// The write follows the read it was decided on: a status another writer changed since is
	// not overwritten.
	before := read(t, key)
	other := before.DeepCopy()
	meta.SetStatusCondition(&other.Status.Conditions, metav1.Condition{Type: "OtherWriter", Status: metav1.ConditionTrue, Reason: "Moved", Message: "moved"})
	if err := admin.Status().Update(ctx, other); err != nil {
		t.Fatal(err)
	}
	err := f.applier.RecordStatus(ctx, before, stalledStatus(before, "Late"))
	if !errors.Is(err, barrier.ErrApplyConflict) {
		t.Errorf("RecordStatus on a read the status moved past: %v; want %v", err, barrier.ErrApplyConflict)
	}
	if c := meta.FindStatusCondition(read(t, key).Status.Conditions, loopruntimev1.TypeStalled); c == nil || c.Reason != "Fenced" {
		t.Errorf("Stalled %+v after the late write, want the reason Fenced kept", c)
	}
}

// A leader the record moved past writes no status: its attempt names a generation the record
// no longer admits.
func TestAStaleLeaderWritesNoStatus(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	release := read(t, key)
	if err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "Current")); err != nil {
		t.Fatalf("RecordStatus of the current leader: %v", err)
	}
	if err := f.writes.Advance(ctx, releaseapply.Environment(f.release), f.applier.Generation+1); err != nil {
		t.Fatal(err)
	}
	release = read(t, key)
	err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "Stale"))
	if err == nil {
		t.Fatal("RecordStatus of a leader the record moved past: nil; want a refusal")
	}
	if c := meta.FindStatusCondition(read(t, key).Status.Conditions, loopruntimev1.TypeStalled); c == nil || c.Reason != "Current" {
		t.Errorf("Stalled %+v after the stale leader's write, want the reason Current kept", c)
	}
}
