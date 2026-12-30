// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// routedServices lists the Services the IngressRoutes of namespace lead to.
func routedServices(t *testing.T, namespace string) []string {
	t.Helper()
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRouteList"})
	if err := admin.List(context.Background(), &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, item := range list.Items {
		// envtest runs no garbage collector: a deleted object stays with its deletion
		// timestamp, and no router serves it from then on.
		if item.GetDeletionTimestamp() != nil {
			continue
		}
		routes, _, _ := unstructured.NestedSlice(item.Object, "spec", "routes")
		for _, route := range routes {
			services, _, _ := unstructured.NestedSlice(route.(map[string]any), "services")
			for _, s := range services {
				if name, _ := s.(map[string]any)["name"].(string); name != "" {
					names = append(names, name)
				}
			}
		}
	}
	return names
}

// collectDeleted is collect for a root whose OwnershipRoot may already be gone, as one with no
// finalizer is once it is deleted: its IngressRoutes still go.
func collectDeleted(t *testing.T, namespace, root string) {
	t.Helper()
	ctx := context.Background()
	for _, r := range ingressRoutesOf(t, namespace, root) {
		if err := admin.Delete(ctx, &r); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	live := &loopruntimev1.OwnershipRoot{}
	switch err := admin.Get(ctx, types.NamespacedName{Namespace: namespace, Name: root}, live); {
	case apierrors.IsNotFound(err):
		return
	case err != nil:
		t.Fatal(err)
	}
	patch := client.MergeFrom(live.DeepCopy())
	live.SetFinalizers(nil)
	if err := admin.Patch(ctx, live, patch); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

// A first revision the API ended stops being served. On a first deploy the stable route
// leads to the candidate's own instance, because nothing is confirmed (FirstRoute.tla). Once
// the API records the candidate as failed and the operator gives it up, no revision of the
// environment is active, so no route may lead to the refused instance and its pods do not
// keep running (#1952).
func TestARefusedFirstRevisionIsNoLongerServed(t *testing.T) {
	for _, outcome := range []loopruntimev1.CandidateOutcomeValue{loopruntimev1.CandidateFailed, loopruntimev1.CandidateCancelled, loopruntimev1.CandidateSuperseded} {
		t.Run(string(outcome), func(t *testing.T) {
			f := effectsFor(t, faults{snapshot: func(ns string) []byte { return servedSnapshot(t, ns, strings.Repeat("a", 64)) }})
			f.applier.RouteConvergence = &heldRoutes{serves: 1}
			f.applyRead(t)
			refused := deploymentsByRoot(t, f.release.Namespace)["web-workload-r1"]
			if refused.Name == "" {
				t.Fatal("the first deploy made no instance of revision 1")
			}
			if got := stableBackend(t, f.release.Namespace); got != refused.Name {
				t.Fatalf("the stable route of the first deploy leads to %s, want the candidate %s", got, refused.Name)
			}
			f.recordOutcome(t, outcome)
			f.settle(t)
			if rec := f.record(t); rec.Confirmed != 0 || rec.Candidate != 0 {
				t.Fatalf("record confirmed %d candidate %d, want revision 1 given up and nothing confirmed", rec.Confirmed, rec.Candidate)
			}
			// The passes the reconciler runs after the give up, the requeue of RevisionEnded
			// included, until every root of revision 1 is being deleted or gone.
			live := func() []string {
				var out []string
				for name, root := range f.record(t).Roots {
					if root.State == roots.StatePreparing || root.State == roots.StateRetained || root.State == roots.StateRetiring {
						out = append(out, name+"="+string(root.State))
					}
				}
				return out
			}
			for pass := 0; pass < 20 && len(live()) > 0; pass++ {
				f.applyRead(t)
				// The garbage collector envtest does not run: the dependents of a root being
				// deleted go, as they would in a cluster.
				for name, root := range f.record(t).Roots {
					if root.State == roots.StateTerminating {
						collectDeleted(t, f.release.Namespace, name)
					}
				}
			}
			if left := live(); len(left) > 0 {
				t.Errorf("roots of the refused revision 1 are still kept after 20 passes: %v", left)
			}
			for _, name := range routedServices(t, f.release.Namespace) {
				if name == refused.Name {
					t.Errorf("an IngressRoute still leads to %s, the instance of the refused revision 1", name)
				}
			}
			// The Deployment goes with its root: the garbage collector deletes the dependents of
			// a root being deleted (roots.Deleter), which envtest does not run.
			if st := f.rootRecord(t, "web-workload-r1").State; st != roots.StateTerminating && st != roots.StateGone {
				t.Errorf("the workload root of the refused revision 1, which owns the Deployment %s, is %s, want it deleted", refused.Name, st)
			}
			// No router serves the refused revision, and the status does not say one does.
			r := read(t, types.NamespacedName{Namespace: f.release.Namespace, Name: f.release.Name})
			if c := meta.FindStatusCondition(r.Status.Conditions, loopruntimev1.TypeRouteConverged); c != nil && c.Status == metav1.ConditionTrue {
				t.Errorf("the refused revision 1 has RouteConverged True: %s", c.Message)
			}
		})
	}
}
