// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// configure plays the operator's apply of a new configuration of the canonical ScaledObject
// (a mode change): it sets the given fields of its spec and removes the ones set to nil.
func configure(t *testing.T, ns, target string, spec map[string]any) {
	t.Helper()
	ctx := context.Background()
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: scalebounds.ScaledObjectName(target)}, so); err != nil {
		t.Fatal(err)
	}
	for field, value := range spec {
		if value == nil {
			unstructured.RemoveNestedField(so.Object, "spec", field)
			continue
		}
		if err := unstructured.SetNestedField(so.Object, value, "spec", field); err != nil {
			t.Fatal(err)
		}
	}
	if err := admin.Update(ctx, so); err != nil {
		t.Fatal(err)
	}
}

// admitted fails the test unless the write was stored.
func admitted(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: want it admitted, got %v", what, err)
	}
}

// A running workload's replicas change only within the bounds of its canonical ScaledObject,
// through the scale subresource and through the Deployment alike.
func TestReplicasStayWithinTheScaledObjectBounds(t *testing.T) {
	ns := environment(t, "bounds")
	dep, _ := served(t, ns, "web", 2)
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(2), "maxReplicaCount": int64(3)})

	refusedByGuard(t, "a write of /scale below the minimum", scaleAs(autoscaler, dep, 1))
	refusedByGuard(t, "a write of /scale above the maximum", scaleAs(autoscaler, dep, 4))
	admitted(t, "a write of /scale at the maximum", scaleAs(autoscaler, dep, 3))
	admitted(t, "a write of /scale at the minimum", scaleAs(autoscaler, dep, 2))

	ctx := context.Background()
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	one := int32(1)
	updated := dep.DeepCopy()
	updated.Spec.Replicas = &one
	refusedByGuard(t, "an update of the deployment below the minimum", admin.Update(ctx, updated))
}

// The bounds admit every count KEDA 2.16 writes for the ScaledObject's configuration: the idle
// count below the minimum, the fallback count outside the bounds, one when it activates a
// workload whose minimum is zero, and up to 100 when no maximum is set.
func TestBoundsAdmitEveryCountKEDAWrites(t *testing.T) {
	type write struct {
		n     int32
		admit bool
	}
	for _, tc := range []struct {
		name   string
		spec   map[string]any
		writes []write
	}{
		{name: "idle", spec: map[string]any{"minReplicaCount": int64(2), "maxReplicaCount": int64(3), "idleReplicaCount": int64(1)},
			writes: []write{{0, false}, {4, false}, {1, true}, {3, true}}},
		{name: "fallback", spec: map[string]any{"minReplicaCount": int64(2), "maxReplicaCount": int64(3),
			"fallback": map[string]any{"failureThreshold": int64(3), "replicas": int64(6)}},
			writes: []write{{7, false}, {1, false}, {6, true}, {2, true}}},
		{name: "activation", spec: map[string]any{"minReplicaCount": int64(0), "maxReplicaCount": int64(0)},
			writes: []write{{1, true}, {2, false}, {0, true}}},
		{name: "defaults", spec: map[string]any{"minReplicaCount": nil, "maxReplicaCount": nil},
			writes: []write{{101, false}, {100, true}, {0, true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := environment(t, "keda-"+tc.name)
			dep, _ := served(t, ns, "web", 2)
			configure(t, ns, "web", tc.spec)
			for _, w := range tc.writes {
				if err := scaleAs(keda, dep, w.n); w.admit {
					admitted(t, fmt.Sprintf("KEDA's write of %d", w.n), err)
				} else {
					refusedByGuard(t, fmt.Sprintf("a write of %d, which KEDA does not write", w.n), err)
				}
			}
		})
	}
}

// The guard fails closed on a bound it cannot read.
func TestUnreadableBoundRefusesTheChange(t *testing.T) {
	ns := environment(t, "badbound")
	dep, _ := served(t, ns, "web", 2)
	configure(t, ns, "web", map[string]any{"minReplicaCount": "two"})
	refusedByGuard(t, "a write of /scale under an unreadable minimum", scaleAs(autoscaler, dep, 3))
}

// The operator's own writes of the replicas meet the same bounds: no writer is exempt.
func TestOperatorWriteOutsideTheBoundsIsRefused(t *testing.T) {
	ns := environment(t, "opwrite")
	served(t, ns, "web", 2)
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(2), "maxReplicaCount": int64(3)})
	ctx := context.Background()
	w := writer(t, ns)
	for _, n := range []int32{1, 4} {
		dep := &appsv1.Deployment{}
		if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, dep); err != nil {
			t.Fatal(err)
		}
		dep.Spec.Replicas = &n
		_, err := w.Update(ctx, dep)
		refusedByGuard(t, "the operator's write outside the bounds", err)
	}
}

// A mode change raises the minimum from 1 to 2. The HPA decided 1 on a read at 2 under the old
// minimum, and its write was admitted before the change. The certification of the new floor
// ends that write with a conditional write; the HPA's retry, with the same 1, meets the new
// bounds and is refused, so the workload keeps the capacity the new floor requires.
func TestLateHPAWriteAfterModeChangeKeepsCapacity(t *testing.T) {
	ns := environment(t, "latemode")
	dep, _ := served(t, ns, "web", 2)
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(1), "maxReplicaCount": int64(3)})
	release, done := heldLateWrite(t, dep, 1)

	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(2)})
	floor, err := chain(t, ns).CertifyFloor(context.Background(), ns, "web")
	if err != nil || floor != 2 {
		t.Fatalf("certify the floor: %d, %v", floor, err)
	}
	release()
	attempts := <-done

	if len(attempts) < 2 || !apierrors.IsConflict(attempts[0]) {
		t.Fatalf("the first attempt should conflict on its resourceVersion and be retried, got %v", attempts)
	}
	refusedByGuard(t, "the HPA's retry under the new minimum", attempts[len(attempts)-1])
	if n := replicasOf(t, ns, "web"); n != 2 {
		t.Fatalf("the deployment has %d replicas, want the floor of 2", n)
	}
}

// The floor rises only once the workload has its capacity: below the new minimum, the
// certification is not yet; at it, the floor is certified.
func TestFloorRisesOnlyAfterCapacity(t *testing.T) {
	ns := environment(t, "floor")
	dep, _ := served(t, ns, "web", 1)
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(1), "maxReplicaCount": int64(3)})
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(2)})
	ctx := context.Background()
	c := chain(t, ns)

	var notYet *scalebounds.NotCertifiedError
	if _, err := c.CertifyFloor(ctx, ns, "web"); !errors.As(err, &notYet) {
		t.Fatalf("the floor of 2 was certified at 1 replica: %v", err)
	}
	admitted(t, "KEDA's write of the new minimum", scaleAs(keda, dep, 2))
	floor, err := c.CertifyFloor(ctx, ns, "web")
	if err != nil || floor != 2 {
		t.Fatalf("certify the floor at 2 replicas: %d, %v", floor, err)
	}
}

// A paused ScaledObject has no floor to certify, and neither has a minimum of zero.
func TestFloorOfAPausedOrZeroMinimumIsNotCertified(t *testing.T) {
	ns := environment(t, "floorzero")
	served(t, ns, "web", 2)
	ctx := context.Background()
	c := chain(t, ns)
	if floor, err := c.CertifyFloor(ctx, ns, "web"); err != nil || floor != 0 {
		t.Fatalf("a minimum of zero: floor %d, %v", floor, err)
	}
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(1)})
	if err := c.Pause(ctx, ns, "web"); err != nil {
		t.Fatal(err)
	}
	var notYet *scalebounds.NotCertifiedError
	if _, err := c.CertifyFloor(ctx, ns, "web"); !errors.As(err, &notYet) {
		t.Fatalf("a floor was certified under a pause: %v", err)
	}
}

// The floor is certified only where the guard is registered as Webhooks describes, and
// answers for the namespace.
func TestFloorCertificationNeedsTheGuard(t *testing.T) {
	ns := environment(t, "floorguard")
	served(t, ns, "web", 2)
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(2)})
	absent := chain(t, ns)
	absent.Registration = "absent"
	if _, err := absent.CertifyFloor(context.Background(), ns, "web"); err == nil {
		t.Error("floor certified with registration absent")
	}

	uncovered := namespaceWith(t, "flooruncovered", nil)
	served(t, uncovered, "web", 2)
	configure(t, uncovered, "web", map[string]any{"minReplicaCount": int64(2)})
	_, err := chain(t, uncovered).CertifyFloor(context.Background(), uncovered, "web")
	var notYet *scalebounds.NotCertifiedError
	if err == nil || errors.As(err, &notYet) || !strings.Contains(err.Error(), "does not answer") {
		t.Fatalf("floor certified where the guard does not answer: want its error, got %v", err)
	}
}

// A ScaledObject being deleted no longer pauses: its pause is not certified.
func TestCertificationRefusesAScaledObjectBeingDeleted(t *testing.T) {
	ns := environment(t, "certdeleting")
	ctx := context.Background()
	dep, so := served(t, ns, "web", 2)
	c := chain(t, ns)
	pausedAtZero(t, c, ns, dep)
	if err := admin.Get(ctx, client.ObjectKeyFromObject(so), so); err != nil {
		t.Fatal(err)
	}
	so.SetFinalizers([]string{"scalebounds.test/hold"})
	if err := admin.Update(ctx, so); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = admin.Patch(context.Background(), so, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
	})
	if err := admin.Delete(ctx, so); err != nil {
		t.Fatal(err)
	}
	var notYet *scalebounds.NotCertifiedError
	if err := c.CertifyPause(ctx, ns, "web"); !errors.As(err, &notYet) {
		t.Fatalf("the pause of a ScaledObject being deleted was certified: %v", err)
	}
}

// A ScaledObject being deleted bounds nothing: KEDA's finalizer may restore the workload to
// the count it had before KEDA scaled it (restoreToOriginalReplicaCount), outside the bounds.
func TestScaledObjectBeingDeletedBoundsNothing(t *testing.T) {
	ns := environment(t, "boundsending")
	ctx := context.Background()
	dep, so := served(t, ns, "web", 2)
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(2), "maxReplicaCount": int64(3)})
	if err := admin.Get(ctx, client.ObjectKeyFromObject(so), so); err != nil {
		t.Fatal(err)
	}
	so.SetFinalizers([]string{"scalebounds.test/hold"})
	if err := admin.Update(ctx, so); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = admin.Patch(context.Background(), so, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
	})
	if err := admin.Delete(ctx, so); err != nil {
		t.Fatal(err)
	}
	admitted(t, "KEDA's restore of the original count while its ScaledObject is being deleted", scaleAs(keda, dep, 5))
}
