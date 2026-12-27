package releaseapply_test

// The operator's writes of a release's status, through the barrier like its effects.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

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

// statusPatch reports whether req is the operator's status write itself: a PATCH of the
// release's status that is not a dry run.
func statusPatch(req *http.Request) bool {
	return req.Method == http.MethodPatch && strings.HasSuffix(req.URL.Path, "/status") && req.URL.Query().Get("dryRun") == ""
}

// releaseUpdate reports whether req is an update of the release itself (a rename or a hand
// back of managedFields).
func releaseUpdate(req *http.Request) bool {
	return req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/environmentreleases/") && !strings.HasSuffix(req.URL.Path, "/status")
}

// A status write whose answer was lost holds the status's fields until its attempt ends: the
// next write ends it on its evidence first (the release moved past the version it was
// conditional on), then writes.
func TestAStatusWriteAfterALostAnswerEndsItFirst(t *testing.T) {
	var lose atomic.Bool
	f := effectsFor(t, faults{lose: func(req *http.Request) bool { return lose.Load() && statusPatch(req) }})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	lose.Store(true)
	release := read(t, key)
	if err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "Lost")); err == nil {
		t.Fatal("RecordStatus with its answer lost: nil, want the lost answer")
	}
	lose.Store(false)
	if open := f.pending(t); len(open) != 1 {
		t.Fatalf("attempts %v open after the lost answer, want the status write's", open)
	}
	release = read(t, key)
	err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "After"))
	if open := f.pending(t); len(open) != 0 {
		t.Fatalf("attempts %v open after the status write that follows a lost answer, want the lost one ended first", open)
	}
	// The hand back of the ended attempt's entry moved the release past the read the write
	// was decided on: the write refuses, and the caller reads again.
	if !errors.Is(err, barrier.ErrApplyConflict) {
		t.Fatalf("the status write after a lost answer: %v; want %v once its hand back moved the release", err, barrier.ErrApplyConflict)
	}
	release = read(t, key)
	if err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "After")); err != nil {
		t.Fatalf("the status write on a read after the hand back: %v", err)
	}
	got := read(t, key)
	if c := meta.FindStatusCondition(got.Status.Conditions, loopruntimev1.TypeStalled); c == nil || c.Reason != "After" {
		t.Errorf("Stalled %+v, want the reason After", c)
	}
	if open := f.pending(t); len(open) != 0 || barrier.HeldByAttempts(got, "status") {
		t.Errorf("attempts %v open and entries of attempts %v on the status, want none", open, barrier.HeldByAttempts(got, "status"))
	}
}

// A status write stored whose hand back failed leaves the status's fields with its
// attempt's manager: the reconciler's next pass hands them back, with no other status write.
func TestTheReconcilerHandsBackAStatusLeftWithAnAttempt(t *testing.T) {
	var refuse, patched atomic.Bool
	f := effectsFor(t, faults{refuse: func(req *http.Request) error {
		// The update before the status write (the rename of the stable entry) goes: only the
		// hand back after it is cut.
		if refuse.Load() && statusPatch(req) {
			patched.Store(true)
		}
		if refuse.Load() && patched.Load() && releaseUpdate(req) {
			return errors.New("the hand back was cut")
		}
		return nil
	}})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	r, err := releaseapply.New(releaseapply.Reconciler{Client: f.operator, Reader: admin, Effects: f.applier, Events: events.NewFakeRecorder(10)})
	if err != nil {
		t.Fatal(err)
	}
	pass := func(what string) reconcile.Result {
		t.Helper()
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return res
	}
	pass("the finalizer's pass")
	pass("the intent's pass")
	refuse.Store(true)
	release := read(t, key)
	if err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "Held")); err == nil {
		t.Fatal("RecordStatus with its hand back cut: nil, want the failure")
	}
	refuse.Store(false)
	if !barrier.HeldByAttempts(read(t, key), "status") {
		t.Fatal("no entry of an attempt on the status after the cut hand back; the test sets up nothing")
	}
	before := len(f.sink.all())
	pass("the pass after the cut hand back")
	for _, e := range f.inNamespace(before) {
		if e.Resource.Resource != "environmentreleases" {
			t.Fatalf("the pass after the cut hand back wrote %s %s %s before it handed the status back", e.Verb, e.Resource.Resource, e.Name)
		}
	}
	got := read(t, key)
	if barrier.HeldByAttempts(got, "status") {
		t.Errorf("entries of attempts left on the status after the reconciler's passes: %+v", got.ManagedFields)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, loopruntimev1.TypeStalled); c == nil || c.Reason != "Held" {
		t.Errorf("Stalled %+v after the hand back, want the reason Held kept", c)
	}
}

// A status write decided on a release that was replaced under its name, or deleted, writes
// nothing to what holds the name now, not even the hand back of an entry left there.
func TestAStatusWriteFollowsTheReleaseItRead(t *testing.T) {
	var refuse atomic.Bool
	f := effectsFor(t, faults{refuse: func(req *http.Request) error {
		if refuse.Load() && releaseUpdate(req) {
			return errors.New("the hand back was cut")
		}
		return nil
	}})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	first := read(t, key)
	if err := admin.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := f.release.DeepCopy()
	second.ResourceVersion, second.UID = "", ""
	if err := admin.Create(ctx, second); err != nil {
		t.Fatal(err)
	}
	// The replacement holds an entry of an attempt that ended: a hand back would write it.
	refuse.Store(true)
	replaced := read(t, key)
	if err := f.applier.RecordStatus(ctx, replaced, stalledStatus(replaced, "Second")); err == nil {
		t.Fatal("RecordStatus with its hand back cut: nil, want the failure")
	}
	refuse.Store(false)
	held := read(t, key)
	if !barrier.HeldByAttempts(held, "status") {
		t.Fatal("no entry of an attempt on the replacement; the test sets up nothing")
	}
	err := f.applier.RecordStatus(ctx, first, stalledStatus(first, "First"))
	if !errors.Is(err, barrier.ErrApplyConflict) {
		t.Errorf("RecordStatus on the replaced release: %v; want %v", err, barrier.ErrApplyConflict)
	}
	if now := read(t, key); now.ResourceVersion != held.ResourceVersion {
		t.Errorf("the replacement moved from %s to %s under a write decided on the release it replaced", held.ResourceVersion, now.ResourceVersion)
	}
	if err := admin.Delete(ctx, held); err != nil {
		t.Fatal(err)
	}
	if err := f.applier.RecordStatus(ctx, held, stalledStatus(held, "Gone")); !errors.Is(err, barrier.ErrApplyConflict) {
		t.Errorf("RecordStatus on a deleted release: %v; want %v", err, barrier.ErrApplyConflict)
	}
}

// The reconciler's own status writes (the intent) go through the barrier: a pass writes the
// intent with no refusal of the fence.
func TestTheReconcilersStatusWritesGoThroughTheBarrier(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	r, err := releaseapply.New(releaseapply.Reconciler{Client: f.operator, Reader: admin, Effects: f.applier, Events: events.NewFakeRecorder(10)})
	if err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"the finalizer's pass", "the intent's pass"} {
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	if got := read(t, key); got.Status.ObservedGeneration != got.Generation || got.Status.Intent == nil {
		t.Errorf("status %+v after the intent's pass, want the intent of generation %d", got.Status, got.Generation)
	}
}

// heldReplacement deletes the release at key and creates another under its name, whose
// status holds an entry of an attempt that ended: a hand back would write it.
func heldReplacement(t *testing.T, key types.NamespacedName, template *loopruntimev1.EnvironmentRelease) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	ctx := context.Background()
	if err := admin.Delete(ctx, read(t, key)); err != nil {
		t.Fatal(err)
	}
	b := template.DeepCopy()
	b.ResourceVersion, b.UID, b.ManagedFields = "", "", nil
	if err := admin.Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	b = read(t, key)
	if err := releaseapply.RecordStatus(ctx, admin, b, stalledStatus(b, "Replacement")); err != nil {
		t.Fatal(err)
	}
	b = read(t, key)
	renamed := false
	for i, e := range b.ManagedFields {
		if e.Manager == releaseapply.FieldManagerStatus && e.Subresource == "status" {
			b.ManagedFields[i].Manager = "barrier/1/an-attempt-that-ended"
			renamed = true
		}
	}
	if !renamed {
		t.Fatalf("no entry of %s on the replacement's status: %+v", releaseapply.FieldManagerStatus, b.ManagedFields)
	}
	if err := admin.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	b = read(t, key)
	if !barrier.HeldByAttempts(b, "status") {
		t.Fatalf("the replacement's status holds no entry of an attempt: %+v", b.ManagedFields)
	}
	return b
}

// releaseGet reports whether req is a read of a release.
func releaseGet(req *http.Request) bool {
	return req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/environmentreleases/")
}

// A release replaced under its name after the status write read it, and before the hand back
// the write starts with reads it, takes nothing of that write: not the hand back of an entry
// left on the replacement.
func TestAHandBackFollowsTheReleaseItRead(t *testing.T) {
	var gets atomic.Int32
	var counting atomic.Bool
	var held *loopruntimev1.EnvironmentRelease
	var f *effectsFixture
	f = effectsFor(t, faults{refuse: func(req *http.Request) error {
		// The first read of the release is the hand back's, which the write starts with.
		if counting.Load() && releaseGet(req) && gets.Add(1) == 1 {
			counting.Store(false)
			held = heldReplacement(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}, f.release)
		}
		return nil
	}})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	first := read(t, key)
	counting.Store(true)
	err := f.applier.RecordStatus(ctx, first, stalledStatus(first, "First"))
	if held == nil {
		t.Fatal("the status write read no release: the test replaced nothing")
	}
	if !errors.Is(err, barrier.ErrApplyConflict) {
		t.Errorf("RecordStatus on a release replaced before its hand back: %v; want %v", err, barrier.ErrApplyConflict)
	}
	if now := read(t, key); now.ResourceVersion != held.ResourceVersion {
		t.Errorf("the replacement moved from %s to %s under a hand back decided on the release it replaced", held.ResourceVersion, now.ResourceVersion)
	}
}

// The reconciler's recovery of a status left with an attempt follows the release it read: a
// replacement under its name takes no hand back of it.
func TestARecoveryFollowsTheReleaseItRead(t *testing.T) {
	f := effectsFor(t, faults{})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	first := read(t, key)
	held := heldReplacement(t, key, f.release)
	if err := f.applier.RecoverStatus(ctx, first); !errors.Is(err, barrier.ErrApplyConflict) {
		t.Errorf("RecoverStatus on a replaced release: %v; want %v", err, barrier.ErrApplyConflict)
	}
	if now := read(t, key); now.ResourceVersion != held.ResourceVersion {
		t.Errorf("the replacement moved from %s to %s under a recovery decided on the release it replaced", held.ResourceVersion, now.ResourceVersion)
	}
}

// A recovery's hand back refused by the API server after the barrier admitted it, whose
// resolution did not reach the record, ends on that answer: the release did not move, so no
// later read would end it, and the status would stay held.
func TestARecoveryEndsItsHandBackOnItsAnswer(t *testing.T) {
	var cut, patched, recovering, sent, failRecord atomic.Bool
	var f *effectsFixture
	f = effectsFor(t, faults{refuse: func(req *http.Request) error {
		if cut.Load() && statusPatch(req) {
			patched.Store(true)
		}
		if cut.Load() && patched.Load() && releaseUpdate(req) {
			return errors.New("the hand back was cut")
		}
		if recovering.Load() && releaseUpdate(req) {
			sent.Store(true)
		}
		// The first write of the record after the hand back is its resolution.
		if sent.Load() && f.isRecordWrite(req) && failRecord.CompareAndSwap(true, false) {
			return errors.New("the record cannot be written")
		}
		return nil
	}})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name}
	cut.Store(true)
	release := read(t, key)
	if err := f.applier.RecordStatus(ctx, release, stalledStatus(release, "Held")); err == nil {
		t.Fatal("RecordStatus with its hand back cut: nil, want the failure")
	}
	cut.Store(false)
	if !barrier.HeldByAttempts(read(t, key), "status") || len(f.pending(t)) != 0 {
		t.Fatalf("status entries %+v and attempts %v open; want an entry of an attempt that ended, the test sets up nothing", read(t, key).ManagedFields, f.pending(t))
	}
	ns := f.release.Namespace
	deniedReleaseUpdates.Store(&ns)
	t.Cleanup(func() { deniedReleaseUpdates.Store(nil) })
	recovering.Store(true)
	failRecord.Store(true)
	held := read(t, key)
	if err := f.applier.RecoverStatus(ctx, held); err == nil {
		t.Fatal("RecoverStatus with its hand back denied: nil, want the denial")
	}
	recovering.Store(false)
	deniedReleaseUpdates.Store(nil)
	if !sent.Load() || failRecord.Load() {
		t.Fatalf("hand back sent %v, the record's write failed %v: the test denied nothing", sent.Load(), !failRecord.Load())
	}
	if now := read(t, key); now.ResourceVersion != held.ResourceVersion {
		t.Fatalf("the denied hand back moved the release from %s to %s: a read would end its attempt, the test proves nothing", held.ResourceVersion, now.ResourceVersion)
	}
	if open := f.pending(t); len(open) != 0 {
		t.Fatalf("attempts %v open after the denied hand back, want its answer to end it", open)
	}
	if err := f.applier.RecoverStatus(ctx, read(t, key)); err != nil {
		t.Fatalf("the recovery after the denial: %v", err)
	}
	if got := read(t, key); barrier.HeldByAttempts(got, "status") {
		t.Errorf("entries of attempts left on the status after the recovery: %+v", got.ManagedFields)
	}
}

// A stalled release whose last status write lost the answer to its hand back ends that
// attempt on its evidence: no later write of the release would look for it.
func TestAStalledReleaseEndsItsLastStatusWrite(t *testing.T) {
	var patched, lose atomic.Bool
	f := effectsFor(t, faults{
		refuse: func(req *http.Request) error {
			if statusPatch(req) {
				patched.Store(true)
			}
			return nil
		},
		lose: func(req *http.Request) bool {
			return patched.Load() && releaseUpdate(req) && lose.CompareAndSwap(true, false)
		},
	})
	foreignConfigMap(t, f, nil)
	lose.Store(true)
	if err := f.apply(t); err == nil {
		t.Fatal("the pass whose stall lost the answer to its hand back: nil, want the lost answer")
	}
	stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
	got := read(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name})
	if lose.Load() || barrier.HeldByAttempts(got, "status") || len(f.pending(t)) != 1 {
		t.Fatalf("answer lost %v, status entries %+v, attempts %v: want the stored hand back's attempt open, the test sets up nothing",
			!lose.Load(), got.ManagedFields, f.pending(t))
	}
	if err := f.apply(t); err != nil {
		t.Fatalf("the stalled release's next pass: %v", err)
	}
	if open := f.pending(t); len(open) != 0 {
		t.Errorf("attempts %v open on a stalled release after its pass, want its last status write's ended", open)
	}
	stalledWith(t, f, releaseapply.ReasonObjectNotOwned)
}
