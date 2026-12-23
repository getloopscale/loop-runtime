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
	r.Status.Components = []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Revision: 3, State: loopruntimev1.ComponentReady, Reason: "Ready"}}
	if !Certify(r, &r.Status, []string{"web"}) {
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
			if Certify(next, &next.Status, []string{"web"}); condition(next.Status, loopruntimev1.TypeReady).Status == metav1.ConditionTrue {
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

func TestSameContentUnderANewGenerationIsANewIntent(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Generation = 2
	d := Admit(r)
	if !d.Persist || d.Effects || d.Status.Intent.Generation != 2 {
		t.Fatalf("persist %t, effects %t, intent generation %d; want a new intent at generation 2 and no effect", d.Persist, d.Effects, d.Status.Intent.Generation)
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
		return loopruntimev1.ComponentStatus{Name: name, Role: "server-direct", Revision: revision, State: loopruntimev1.ComponentReady, Reason: "Ready"}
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
		{"a server ready and its worker progressing", []loopruntimev1.ComponentStatus{ready("web", 3), {Name: "worker", Role: "worker-replicas", Revision: 3, State: loopruntimev1.ComponentProgressing, Reason: "ReplicasNotConverged"}}, []string{"web", "worker"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
		{"a component paused", []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Revision: 3, State: loopruntimev1.ComponentPaused, Reason: "Paused"}}, []string{"web"}, 1, metav1.ConditionFalse, ReasonComponentsNotReady},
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
			Certify(r, &r.Status, tc.declared)
			c := condition(r.Status, loopruntimev1.TypeReady)
			if c == nil || c.Status != tc.want || c.Reason != tc.reason || c.ObservedGeneration != tc.generation {
				t.Fatalf("Ready %+v, want %s/%s at generation %d", c, tc.want, tc.reason, tc.generation)
			}
		})
	}
}

func TestReadyNeedsTheObservedGenerationOfTheRelease(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Status.Components = []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Revision: 3, State: loopruntimev1.ComponentReady, Reason: "Ready"}}
	r.Status.ObservedGeneration = 0
	Certify(r, &r.Status, []string{"web"})
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonGenerationChanged {
		t.Fatalf("a status computed from generation 0 for a release at generation 1: Ready %+v, want False/%s", c, ReasonGenerationChanged)
	}
}

func TestReadyNeedsTheIntentOfTheSpec(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	r.Status.Components = []loopruntimev1.ComponentStatus{{Name: "web", Role: "server-direct", Revision: 3, State: loopruntimev1.ComponentReady, Reason: "Ready"}}
	// The spec moved to revision 4 and the status claims the new generation, with the intent
	// and the observations of revision 3.
	r.Spec.Revision, r.Spec.Snapshot, r.Generation = 4, []byte("snapshot-4"), 2
	r.Status.ObservedGeneration = 2
	Certify(r, &r.Status, []string{"web"})
	if c := condition(r.Status, loopruntimev1.TypeReady); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonGenerationChanged {
		t.Fatalf("revision 4 with the intent of revision 3: Ready %+v, want False/%s", c, ReasonGenerationChanged)
	}
}

func TestStatusMessagesStayWithinTheirBound(t *testing.T) {
	r := accepted(t, release(1, 3, 1, "snapshot-3"))
	long := strings.Repeat("é", 3*loopruntimev1.MaxStatusMessageLength)
	setCondition(&r.Status, 1, loopruntimev1.TypeStalled, metav1.ConditionTrue, "Long", long)
	m := condition(r.Status, loopruntimev1.TypeStalled).Message
	if n := utf8.RuneCountInString(m); n != loopruntimev1.MaxStatusMessageLength || !utf8.ValidString(m) {
		t.Fatalf("message of %d characters (valid UTF-8: %t), want %d", n, utf8.ValidString(m), loopruntimev1.MaxStatusMessageLength)
	}
}
