// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"strings"
	"testing"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

func release(epoch, revision, generation int64, snapshot string) *loopruntimev1.EnvironmentRelease {
	return &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "env", Namespace: "app", Generation: generation,
			Finalizers: []string{loopruntimev1.EnvironmentReleaseFinalizer}},
		Spec: loopruntimev1.EnvironmentReleaseSpec{Epoch: epoch, Revision: revision, Snapshot: []byte(snapshot)},
	}
}

// accepted returns r with the status Admit records for it, as if it were persisted.
func accepted(t *testing.T, r *loopruntimev1.EnvironmentRelease) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	d := Admit(r)
	if !d.Persist || d.Effects {
		t.Fatalf("admit of epoch %d revision %d: persist %t, effects %t; want the intent recorded first and no effect", r.Spec.Epoch, r.Spec.Revision, d.Persist, d.Effects)
	}
	r = r.DeepCopy()
	r.Status = d.Status
	return r
}

func condition(st loopruntimev1.EnvironmentReleaseStatus, typ string) *metav1.Condition {
	return meta.FindStatusCondition(st.Conditions, typ)
}

func TestNoEffectBeforeTheIntentIsRecorded(t *testing.T) {
	r := release(1, 3, 1, "snapshot-3")
	d := Admit(r)
	if !d.Persist || d.Effects {
		t.Fatalf("a release without an intent: persist %t, effects %t; want the intent recorded and no effect", d.Persist, d.Effects)
	}
	want := loopruntimev1.ReleaseIntent{Epoch: 1, Revision: 3, Generation: 1, SnapshotDigest: SnapshotDigest([]byte("snapshot-3"))}
	if d.Status.Intent == nil || *d.Status.Intent != want {
		t.Fatalf("intent %+v, want %+v", d.Status.Intent, want)
	}
	if d.Status.Phase != loopruntimev1.ReleaseAccepted || d.Status.ObservedGeneration != 1 || d.Status.ObservedRevision != 3 {
		t.Fatalf("phase %s, observed generation %d, revision %d; want Accepted, 1, 3", d.Status.Phase, d.Status.ObservedGeneration, d.Status.ObservedRevision)
	}
	if c := condition(d.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonRevisionAccepted {
		t.Fatalf("Ready condition %+v, want False/%s", c, ReasonRevisionAccepted)
	}

	again := Admit(accepted(t, r))
	if again.Persist || !again.Effects {
		t.Fatalf("a release whose intent is recorded: persist %t, effects %t; want effects and nothing to record", again.Persist, again.Effects)
	}
}

func TestNewRevisionInvalidatesReadiness(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Status.Components = []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 3, Generation: 1, State: loopruntimev1.ComponentReady, Reason: "Ready"}}
	if !Certify(r, &r.Status, []string{"web"}, "") {
		t.Fatal("certifying revision 3 changed nothing")
	}
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("revision 3 with its component ready: Ready %+v, want True", c)
	}

	for _, tc := range []struct {
		name               string
		epoch, revision, g int64
	}{
		{"a higher revision", 1, 4, 2},
		{"a higher epoch with a lower revision", 2, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := r.DeepCopy()
			next.Spec.Epoch, next.Spec.Revision, next.Generation = tc.epoch, tc.revision, tc.g
			next.Spec.Snapshot = []byte("snapshot-next")
			d := Admit(next)
			if !d.Persist || d.Effects {
				t.Fatalf("persist %t, effects %t; want the new intent recorded first and no effect", d.Persist, d.Effects)
			}
			if c := condition(d.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.ObservedGeneration != tc.g {
				t.Fatalf("Ready after a new revision %+v; want False at generation %d", c, tc.g)
			}
			if len(d.Status.Components) != 0 {
				t.Fatalf("the observations of revision 3 survived the new intent: %+v", d.Status.Components)
			}
			next.Status = d.Status
			if Certify(next, &next.Status, []string{"web"}, ""); condition(next.Status, loopruntimev1.TypeReady).Status == metav1.ConditionTrue {
				t.Fatal("the new revision is certified with no observation of its own")
			}
		})
	}
}

func TestOlderOrChangedSpecIsRefused(t *testing.T) {
	r := accepted(t, release(2, 5, 3, "snapshot-5"))
	for _, tc := range []struct {
		name, reason       string
		epoch, revision, g int64
		snapshot           string
	}{
		{"a lower revision", ReasonRevisionRegressed, 2, 4, 4, "snapshot-4"},
		{"a lower epoch with a higher revision", ReasonRevisionRegressed, 1, 9, 4, "snapshot-9"},
		{"the same revision with another snapshot", ReasonSnapshotChanged, 2, 5, 4, "snapshot-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := r.DeepCopy()
			next.Spec.Epoch, next.Spec.Revision, next.Generation, next.Spec.Snapshot = tc.epoch, tc.revision, tc.g, []byte(tc.snapshot)
			d := Admit(next)
			if d.Effects {
				t.Fatal("a refused spec may start effects")
			}
			if *d.Status.Intent != *r.Status.Intent {
				t.Fatalf("the intent moved to %+v, want it kept at %+v", d.Status.Intent, r.Status.Intent)
			}
			if c := condition(d.Status, loopruntimev1.TypeStalled); c == nil || c.Status != metav1.ConditionTrue || c.Reason != tc.reason {
				t.Fatalf("Stalled %+v, want True/%s", c, tc.reason)
			}
			next.Status = d.Status
			if again := Admit(next); again.Persist || again.Effects {
				t.Fatalf("the refusal on record: persist %t, effects %t; want nothing", again.Persist, again.Effects)
			}
		})
	}
}

// certified returns r accepted, with its one component web observed Ready for its intent
// and the status certified.
func certified(t *testing.T, r *loopruntimev1.EnvironmentRelease) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	r = accepted(t, r)
	r.Status.Components = []loopruntimev1.ComponentStatus{observed("web", *r.Status.Intent, loopruntimev1.ComponentReady)}
	Certify(r, &r.Status, []string{"web"}, "")
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("a release with its component ready: Ready %+v, want True", c)
	}
	return r
}

func observed(name string, intent loopruntimev1.ReleaseIntent, state loopruntimev1.ComponentState) loopruntimev1.ComponentStatus {
	return loopruntimev1.ComponentStatus{Name: name, Role: "server-direct", Epoch: intent.Epoch, Revision: intent.Revision,
		Generation: intent.Generation, State: state, Reason: string(state)}
}

func TestRefusedSpecWithdrawsReadiness(t *testing.T) {
	r := certified(t, release(2, 5, 3, "snapshot-5"))
	for _, tc := range []struct {
		name, reason       string
		epoch, revision, g int64
		snapshot           string
	}{
		{"a lower revision", ReasonRevisionRegressed, 2, 4, 4, "snapshot-4"},
		{"a lower epoch with a higher revision", ReasonRevisionRegressed, 1, 9, 4, "snapshot-9"},
		{"the same revision with another snapshot", ReasonSnapshotChanged, 2, 5, 4, "snapshot-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := r.DeepCopy()
			next.Spec.Epoch, next.Spec.Revision, next.Generation, next.Spec.Snapshot = tc.epoch, tc.revision, tc.g, []byte(tc.snapshot)
			d := Admit(next)
			if !d.Persist || d.Effects {
				t.Fatalf("a refused spec: persist %t, effects %t; want the refusal recorded and no effect", d.Persist, d.Effects)
			}
			if c := condition(d.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != tc.reason || c.ObservedGeneration != tc.g {
				t.Fatalf("a refused spec kept Ready %+v, want False/%s at generation %d", c, tc.reason, tc.g)
			}
		})
	}
}

func TestSameContentUnderANewGenerationIsANewIntent(t *testing.T) {
	r := certified(t, release(1, 3, 1, "snapshot-3"))
	r.Generation = 2
	d := Admit(r)
	if !d.Persist || d.Effects || d.Status.Intent.Generation != 2 {
		t.Fatalf("persist %t, effects %t, intent generation %d; want a new intent at generation 2 and no effect", d.Persist, d.Effects, d.Status.Intent.Generation)
	}
	if c := condition(d.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || len(d.Status.Components) != 0 {
		t.Fatalf("a new generation of the same content: Ready %+v, components %+v; want False and no observation", c, d.Status.Components)
	}
}

func TestReadyNeedsObservationsOfTheIntent(t *testing.T) {
	r := accepted(t, release(2, 3, 4, "snapshot-3"))
	intent := *r.Status.Intent
	for _, tc := range []struct {
		name   string
		change func(*loopruntimev1.ComponentStatus)
	}{
		{"an observation of another epoch", func(c *loopruntimev1.ComponentStatus) { c.Epoch = 1 }},
		{"an observation of another revision", func(c *loopruntimev1.ComponentStatus) { c.Revision = 2 }},
		{"an observation of another generation", func(c *loopruntimev1.ComponentStatus) { c.Generation = 3 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := r.DeepCopy()
			obs := observed("web", intent, loopruntimev1.ComponentReady)
			tc.change(&obs)
			next.Status.Components = []loopruntimev1.ComponentStatus{obs}
			Certify(next, &next.Status, []string{"web"}, "")
			if c := condition(next.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonComponentsNotReady {
				t.Fatalf("%s certified: Ready %+v, want False/%s", tc.name, c, ReasonComponentsNotReady)
			}
		})
	}
}

func TestReadyNeedsTheObservedRevisionOfTheIntent(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Status.ObservedRevision = 1
	r.Status.Components = []loopruntimev1.ComponentStatus{observed("web", *r.Status.Intent, loopruntimev1.ComponentReady)}
	Certify(r, &r.Status, []string{"web"}, "")
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonGenerationChanged {
		t.Fatalf("a status that observed revision 1 certified revision 3: Ready %+v, want False/%s", c, ReasonGenerationChanged)
	}
}

func TestDeletingReleaseIsNeverReady(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*loopruntimev1.EnvironmentRelease)
	}{
		{"a release being deleted", func(r *loopruntimev1.EnvironmentRelease) { r.DeletionTimestamp = &metav1.Time{} }},
		{"a status in the Deleting phase", func(r *loopruntimev1.EnvironmentRelease) { r.Status.Phase = loopruntimev1.ReleaseDeleting }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := accepted(t, release(1, 3, 1, "snapshot-3"))
			r.Status.Components = []loopruntimev1.ComponentStatus{observed("web", *r.Status.Intent, loopruntimev1.ComponentReady)}
			tc.change(r)
			Certify(r, &r.Status, []string{"web"}, "")
			if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonDeleting {
				t.Fatalf("%s certified: Ready %+v, want False/%s", tc.name, c, ReasonDeleting)
			}
		})
	}
}

// kstatus reads Reconciling=True as in progress before it reads Ready.
func TestCertifiedReleaseIsNotReconciling(t *testing.T) {
	r := certified(t, release(1, 3, 1, "snapshot-3"))
	if c := condition(r.Status, loopruntimev1.TypeReconciling); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("a certified release: Reconciling %+v, want False", c)
	}
	r.Status.Components[0].State = loopruntimev1.ComponentProgressing
	Certify(r, &r.Status, []string{"web"}, "")
	if c := condition(r.Status, loopruntimev1.TypeReconciling); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("a release with a component progressing: Reconciling %+v, want True", c)
	}
}

func TestDeletionStartsNoEffect(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	now := metav1.Now()
	r.DeletionTimestamp = &now
	d := Admit(r)
	if d.Effects || !d.Persist || d.Status.Phase != loopruntimev1.ReleaseDeleting {
		t.Fatalf("persist %t, effects %t, phase %s; want Deleting recorded and no effect", d.Persist, d.Effects, d.Status.Phase)
	}
	if c := condition(d.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonDeleting {
		t.Fatalf("Ready while deleting %+v, want False/%s", c, ReasonDeleting)
	}
}

func TestReadyNeedsEveryDeclaredComponentOfTheRevision(t *testing.T) {
	ready := func(name string, revision int64) loopruntimev1.ComponentStatus {
		return loopruntimev1.ComponentStatus{Name: name, Role: "server-direct", Epoch: 1, Revision: revision, Generation: 1, State: loopruntimev1.ComponentReady, Reason: "Ready"}
	}
	paused := func(name string, revision int64) loopruntimev1.ComponentStatus {
		return loopruntimev1.ComponentStatus{Name: name, Role: "server-direct", Epoch: 1, Revision: revision, Generation: 1, State: loopruntimev1.ComponentPaused, Reason: "Paused"}
	}
	for _, tc := range []struct {
		name       string
		components []loopruntimev1.ComponentStatus
		declared   []string
		generation int64
		want       metav1.ConditionStatus
		reason     string
	}{
		{"every component ready", []loopruntimev1.ComponentStatus{ready("web", 3), ready("worker", 3)}, []string{"web", "worker"}, 1, metav1.ConditionTrue, ReasonAllComponentsReady},
		{"a server ready and its worker progressing", []loopruntimev1.ComponentStatus{ready("web", 3), {Name: "worker", Role: "worker-replicas", Epoch: 1, Revision: 3, Generation: 1, State: loopruntimev1.ComponentProgressing, Reason: "ReplicasNotConverged"}}, []string{"web", "worker"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"a component paused", []loopruntimev1.ComponentStatus{paused("web", 3)}, []string{"web"}, 1, metav1.ConditionTrue, ReasonAllComponentsCertified},
		{"a server paused and its worker paused", []loopruntimev1.ComponentStatus{paused("web", 3), paused("worker", 3)}, []string{"web", "worker"}, 1, metav1.ConditionTrue, ReasonAllComponentsCertified},
		{"a server paused and its worker ready", []loopruntimev1.ComponentStatus{paused("web", 3), ready("worker", 3)}, []string{"web", "worker"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"a server paused and its worker progressing", []loopruntimev1.ComponentStatus{paused("web", 3), {Name: "worker", Role: "worker-replicas", Epoch: 1, Revision: 3, Generation: 1, State: loopruntimev1.ComponentProgressing, Reason: "ReplicasNotConverged"}}, []string{"web", "worker"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"a component paused for the previous revision", []loopruntimev1.ComponentStatus{paused("web", 2)}, []string{"web"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"a declared component not observed", []loopruntimev1.ComponentStatus{ready("web", 3)}, []string{"web", "worker"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"a component ready for the previous revision", []loopruntimev1.ComponentStatus{ready("web", 2)}, []string{"web"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"a component observed twice", []loopruntimev1.ComponentStatus{ready("web", 3), ready("web", 3)}, []string{"web"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"a component declared twice", []loopruntimev1.ComponentStatus{ready("web", 3)}, []string{"web", "web"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"an observed component the revision does not declare", []loopruntimev1.ComponentStatus{ready("web", 3), ready("old", 3)}, []string{"web"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"no component declared", nil, nil, 1, metav1.ConditionFalse, ReasonNoComponents},
		{"a status of an older generation", []loopruntimev1.ComponentStatus{ready("web", 3)}, []string{"web"}, 2, metav1.ConditionFalse, ReasonGenerationChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := accepted(t, release(1, 3, 1, "snapshot-3"))
			r.Status.Components = tc.components
			r.Generation = tc.generation
			Certify(r, &r.Status, tc.declared, "")
			c := condition(r.Status, loopruntimev1.TypeReady)
			if c == nil || c.Status != tc.want || c.Reason != tc.reason || c.ObservedGeneration != tc.generation {
				t.Fatalf("%s: Ready %+v, want %s/%s at generation %d", tc.name, c, tc.want, tc.reason, tc.generation)
			}
		})
	}
}

func TestReadyNeedsTheObservedGenerationOfTheRelease(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Status.Components = []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 3, Generation: 1, State: loopruntimev1.ComponentReady, Reason: "Ready"}}
	r.Status.ObservedGeneration = 0
	Certify(r, &r.Status, []string{"web"}, "")
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonGenerationChanged {
		t.Fatalf("a status computed from generation 0 for a release at generation 1: Ready %+v, want False/%s", c, ReasonGenerationChanged)
	}
}

func TestReadyNeedsTheIntentOfTheSpec(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Status.Components = []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 3, Generation: 1, State: loopruntimev1.ComponentReady, Reason: "Ready"}}
	// The spec moved to revision 4 and the status claims the new generation, with the intent
	// and the observations of revision 3.
	r.Spec.Revision, r.Spec.Snapshot, r.Generation = 4, []byte("snapshot-4"), 2
	r.Status.ObservedGeneration = 2
	Certify(r, &r.Status, []string{"web"}, "")
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonGenerationChanged {
		t.Fatalf("revision 4 with the intent of revision 3: Ready %+v, want False/%s", c, ReasonGenerationChanged)
	}
}

func TestReadyNeedsEveryFieldOfTheSpecsIntent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*loopruntimev1.ReleaseIntent)
	}{
		{"an intent of another epoch", func(i *loopruntimev1.ReleaseIntent) { i.Epoch = 2 }},
		{"an intent of another generation", func(i *loopruntimev1.ReleaseIntent) { i.Generation = 2 }},
		{"an intent of another snapshot", func(i *loopruntimev1.ReleaseIntent) { i.SnapshotDigest = SnapshotDigest([]byte("other")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := accepted(t, release(1, 3, 1, "snapshot-3"))
			tc.change(r.Status.Intent)
			r.Status.Components = []loopruntimev1.ComponentStatus{observed("web", *r.Status.Intent, loopruntimev1.ComponentReady)}
			Certify(r, &r.Status, []string{"web"}, "")
			if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonGenerationChanged {
				t.Fatalf("%s certified: Ready %+v, want False/%s", tc.name, c, ReasonGenerationChanged)
			}
		})
	}
}

func TestStatusMessagesStayWithinTheirBound(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	for _, tc := range []struct {
		name, message string
		cut           bool
	}{
		{"1024 one-byte characters", strings.Repeat("x", loopruntimev1.MaxStatusMessageLength), false},
		{"two-byte characters past the bound", strings.Repeat("é", 513), true},
		{"four-byte characters past the bound", strings.Repeat("😀", loopruntimev1.MaxStatusMessageLength), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCondition(&r.Status, 1, loopruntimev1.TypeStalled, metav1.ConditionTrue, "Long", tc.message)
			m := condition(r.Status, loopruntimev1.TypeStalled).Message
			if len(m) > loopruntimev1.MaxStatusMessageLength || !utf8.ValidString(m) || (m != tc.message) != tc.cut {
				t.Fatalf("message of %d bytes (valid UTF-8: %t, cut: %t), want at most %d bytes, cut %t",
					len(m), utf8.ValidString(m), m != tc.message, loopruntimev1.MaxStatusMessageLength, tc.cut)
			}
			if tc.cut && (!strings.HasSuffix(m, "…") || len(m) < loopruntimev1.MaxStatusMessageLength-4) {
				t.Fatalf("a cut message of %d bytes ends with %q; want the ellipsis and the bound filled to its last character", len(m), m[len(m)-6:])
			}
		})
	}
}

// A revision whose components are all Ready is not certified while the objects it defers on
// a root it shares with the confirmed revision cannot be written: once the API activated it,
// the cell could only stall on its confirmation, never give it up.
func TestARevisionWhoseDeferredObjectsCannotBeWrittenIsNotCertified(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Status.Components = []loopruntimev1.ComponentStatus{observed("web", *r.Status.Intent, loopruntimev1.ComponentReady)}
	refusal := "ObjectNotOwned: PodDisruptionBudget shop/web is not controlled by root web-workload-r1"
	Certify(r, &r.Status, []string{"web"}, refusal)
	c := condition(r.Status, loopruntimev1.TypeReady)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonDeferredWriteRefused || !strings.Contains(c.Message, refusal) {
		t.Fatalf("Ready with the deferred objects refused = %+v, want False, %s, naming the refusal", c, ReasonDeferredWriteRefused)
	}
	if rc := condition(r.Status, loopruntimev1.TypeReconciling); rc == nil || rc.Status != metav1.ConditionTrue {
		t.Fatalf("Reconciling with the deferred objects refused = %+v, want True", rc)
	}
	Certify(r, &r.Status, []string{"web"}, "")
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("Ready once the deferred objects go = %+v, want True", c)
	}
}

// The refusal stays the reason while a component is not Ready: it does not wait on the
// component, so the status does not trade it for the component's reason.
func TestADeferredRefusalOutranksAComponentNotReady(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Status.Components = []loopruntimev1.ComponentStatus{observed("web", *r.Status.Intent, loopruntimev1.ComponentProgressing)}
	refusal := "ObjectNotOwned: PodDisruptionBudget shop/web is not controlled by root web-workload-r1"
	Certify(r, &r.Status, []string{"web"}, refusal)
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonDeferredWriteRefused {
		t.Fatalf("Ready with a component progressing and the deferred objects refused = %+v, want False, %s", c, ReasonDeferredWriteRefused)
	}
}

// A revision with no root at all, the removal of the environment's last app, is Ready as
// Empty once the status is the intent's: there is nothing of it to bring up. It is held to
// the same intent as any other revision, and an observation left from a revision that had
// components is not one of it.
func TestAnEmptyRevisionIsReadyAsEmpty(t *testing.T) {
	stale := loopruntimev1.ComponentStatus{Name: "web", Role: "server-direct", Epoch: 1, Revision: 2, Generation: 1, State: loopruntimev1.ComponentReady, Reason: "Ready"}
	for _, tc := range []struct {
		name       string
		mutate     func(r *loopruntimev1.EnvironmentRelease)
		want       metav1.ConditionStatus
		reason     string
		reconciles metav1.ConditionStatus
	}{
		{"the intent's status", func(*loopruntimev1.EnvironmentRelease) {}, metav1.ConditionTrue, ReasonEmpty, metav1.ConditionFalse},
		{"a status of an older generation", func(r *loopruntimev1.EnvironmentRelease) { r.Generation = 2 }, metav1.ConditionFalse, ReasonGenerationChanged, metav1.ConditionTrue},
		{"a component left from the revision before", func(r *loopruntimev1.EnvironmentRelease) {
			r.Status.Components = []loopruntimev1.ComponentStatus{stale}
		}, metav1.ConditionFalse, ReasonComponentsNotReady, metav1.ConditionTrue},
		{"a release being deleted", func(r *loopruntimev1.EnvironmentRelease) { r.Status.Phase = loopruntimev1.ReleaseDeleting }, metav1.ConditionFalse, ReasonDeleting, metav1.ConditionTrue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := accepted(t, release(1, 3, 1, "snapshot-3"))
			tc.mutate(r)
			CertifyEmpty(r, &r.Status)
			c := condition(r.Status, loopruntimev1.TypeReady)
			if c == nil || c.Status != tc.want || c.Reason != tc.reason || c.ObservedGeneration != r.Generation {
				t.Fatalf("Ready %+v, want %s/%s at generation %d", c, tc.want, tc.reason, r.Generation)
			}
			if rc := condition(r.Status, loopruntimev1.TypeReconciling); rc == nil || rc.Status != tc.reconciles {
				t.Fatalf("Reconciling %+v, want %s", rc, tc.reconciles)
			}
		})
	}
}

// A revision with roots but no long-running component is not Empty: it keeps definitions
// (DefinitionReady, §6.3), which this operator does not certify yet.
func TestARevisionWithoutComponentsIsNotEmpty(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	Certify(r, &r.Status, nil, "")
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonNoComponents {
		t.Fatalf("Ready %+v, want False/%s", c, ReasonNoComponents)
	}
}
