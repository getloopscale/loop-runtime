// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"errors"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// The prune of a root's dependents (#1710, formal/delivery/DependentDelete.tla).
//
// A revision that reuses a root another revision wrote (a scale only change reuses the
// confirmed workload root) finds there the objects that revision declared. What it does not
// declare goes, through the barrier's fenced DELETE (barrier.Writer.Delete): the candidate's
// pass deletes the confirmed revision's objects it drops (a ScaledObject, when it moves to
// fixed replicas), and the restore of a candidate given up deletes what only the candidate put
// there (a PodDisruptionBudget). The order is fixed: a pass first applies what its revision
// declares, then prunes, and a pass that deleted anything does not certify: the next one,
// once the deletions ended (FinishCondemned at its start), applies again and certifies. The
// autoscaler of a ScaledObject may write the replicas until its HPA is gone, which the
// foreground DELETE waits for, so only the write after it holds (CertifiedHasCapacity).
//
// An object of Traefik's group under a root (the revision Middleware of a workload) may be
// what a route the routers still serve leads through: a pass and a confirmation hold it, and
// it goes with its root, whose retirement waits for the routers (retireUnused). A revision
// that drops the revision Middleware has routes the probe cannot prove (servedRoutes), so no
// later pass could tell when the routers stopped leading through it (GHoldRouterObjects). The
// restore deletes one at once: what the candidate alone put there only the candidate's routes
// name, and the routes of the confirmed revision never went away.

// ErrDependentsLeaving is a write of a root's objects that deleted a dependent the revision
// does not declare, or found one still terminating: the next call, once it is gone, writes
// the root again. It is transient.
var ErrDependentsLeaving = errors.New("dependents the revision does not declare are being deleted")

// interceptorRoute is the group and kind the prune leaves alone: the switch out of HTTP at
// zero is to remove an InterceptorRoute only once every router serves the Service again
// (ApplyDesign.tla GDropAfterRoute), and no prune can tell when that is.
var interceptorRoute = schema.GroupKind{Group: "http.keda.sh", Kind: "InterceptorRoute"}

// scaledObject is KEDA's autoscaler, which the prune deletes in the foreground.
var scaledObject = schema.GroupKind{Group: "keda.sh", Kind: "ScaledObject"}

// routerGroup is the API group of the objects Traefik's routers read.
const routerGroup = "traefik.io"

// routeObjects are the undeclared objects of routerGroup a prune may delete, by objectKey;
// it holds every other one.
type routeObjects map[string]bool

// holdRouteObjects deletes no object of routerGroup.
var holdRouteObjects routeObjects

// candidateRouteObjects are the objects of routerGroup the candidate's copy declares on the
// shared roots: the only ones a restore may delete. One the candidate dropped from an older
// revision may still be named by a route of that revision the routers serve.
func candidateRouteObjects(candidate []celldelivery.SnapshotObject) routeObjects {
	out := routeObjects{}
	for _, o := range candidate {
		if u := (unstructured.Unstructured{Object: o.Manifest}); u.GroupVersionKind().Group == routerGroup {
			out[manifestKey(o.Manifest)] = true
		}
	}
	return out
}

// pruneRoots deletes, under each root of owners, every dependent the root's objects in
// declared do not name: an object whose controller owner is the root, listed live at every
// resource the barrier admitted a write to, but for those of routerGroup when routeObjs holds
// them and for those keep names. It returns how many dependents it deleted or found still
// going.
func (a *Applier) pruneRoots(ctx context.Context, w *barrier.Writer, namespace string, owners map[string]*loopruntimev1.OwnershipRoot, declared []celldelivery.SnapshotObject, routeObjs routeObjects, keep map[string]bool) (int, error) {
	if len(owners) == 0 {
		return 0, nil
	}
	named := map[types.UID]map[string]bool{}
	for _, o := range declared {
		root, ok := owners[o.Root]
		if !ok {
			continue
		}
		if named[root.UID] == nil {
			named[root.UID] = map[string]bool{}
		}
		named[root.UID][manifestKey(o.Manifest)] = true
	}
	byUID := map[types.UID]*loopruntimev1.OwnershipRoot{}
	for _, root := range owners {
		byUID[root.UID] = root
	}
	rec, err := w.Record.Get(ctx, w.Environment)
	if err != nil {
		return 0, err
	}
	seen := map[types.UID]bool{}
	var undeclared []*unstructured.Unstructured
	var roots []types.UID
	for _, gvr := range rec.GVRs() {
		list, err := a.Dynamic.Resource(gvr).Namespace(namespace).List(ctx, listAll)
		if err != nil {
			return 0, fmt.Errorf("list %s in %s for the prune: %w", gvr, namespace, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			if seen[obj.GetUID()] {
				continue
			}
			owner, ok := controllerRoot(obj)
			if !ok || byUID[owner] == nil {
				continue
			}
			seen[obj.GetUID()] = true
			if obj.GroupVersionKind().GroupKind() == interceptorRoute {
				continue
			}
			key := objectKey(obj.GroupVersionKind().Group, obj.GetKind(), obj.GetName())
			if named[owner][key] || keep[key] {
				continue
			}
			if obj.GroupVersionKind().Group == routerGroup && !routeObjs[objectKey(routerGroup, obj.GetKind(), obj.GetName())] {
				continue
			}
			undeclared = append(undeclared, obj)
			roots = append(roots, owner)
		}
	}
	order := make([]int, len(undeclared))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		x, y := undeclared[order[i]], undeclared[order[j]]
		return objectKey(x.GroupVersionKind().Group, x.GetKind(), x.GetName()) < objectKey(y.GroupVersionKind().Group, y.GetKind(), y.GetName())
	})
	for _, i := range order {
		obj := undeclared[i]
		if obj.GetDeletionTimestamp() != nil {
			continue
		}
		var opts []barrier.DeleteOption
		if obj.GroupVersionKind().GroupKind() == scaledObject {
			// Its HPA goes first: until then it may still write the Deployment's replicas.
			opts = append(opts, barrier.Foreground())
		}
		if _, err := w.Delete(ctx, obj, roots[i], opts...); err != nil {
			return 0, fmt.Errorf("prune %s %s/%s: %w", obj.GetKind(), namespace, obj.GetName(), err)
		}
	}
	return len(undeclared), nil
}

// listAll lists every object of a collection, from the API server.
var listAll = metav1.ListOptions{}

// controllerRoot is the UID of the OwnershipRoot obj names as its controller.
func controllerRoot(obj *unstructured.Unstructured) (types.UID, bool) {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.APIVersion == loopruntimev1.GroupVersion.String() && ref.Kind == "OwnershipRoot" {
			return ref.UID, true
		}
	}
	return "", false
}

// manifestKey names a snapshot object by its group, kind and name, as objectKey names a live
// one.
func manifestKey(manifest map[string]any) string {
	u := unstructured.Unstructured{Object: manifest}
	gvk := u.GroupVersionKind()
	return objectKey(gvk.Group, gvk.Kind, u.GetName())
}

func objectKey(group, kind, name string) string { return group + "|" + kind + "|" + name }
