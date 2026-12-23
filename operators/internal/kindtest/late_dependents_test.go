// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// blockerFinalizer keeps the blocking dependent of a root, and with it the root's foreground
// deletion, until the test lets them go.
const blockerFinalizer = "kindtest.runtime.getloopscale.com/blocker"

// producer is a controller of the cell that derives an object from a root, outside the
// barrier: the object it creates names the root as owner, by UID.
type producer struct {
	name string
	// setup makes what the root needs first, and waits for what that derives, so that the
	// hold point takes the producer's CREATE and nothing else.
	setup   func(t *testing.T, ns string)
	root    func(t *testing.T, ns string) *unstructured.Unstructured
	rootGVR schema.GroupVersionResource
	depGVR  schema.GroupVersionResource
	// outlivesNamespace, when set, says why the window after the namespace is gone is not
	// tested for this producer.
	outlivesNamespace string
}

var (
	deployments = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	replicaSets = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	pods        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

func producers() []producer {
	return []producer{
		{name: "deployment", root: func(t *testing.T, ns string) *unstructured.Unstructured {
			return workload(t, "apps/v1", "Deployment", ns, "web", 1)
		},
			rootGVR: deployments, depGVR: replicaSets},
		{name: "replicaset", root: func(t *testing.T, ns string) *unstructured.Unstructured {
			return workload(t, "apps/v1", "ReplicaSet", ns, "web", 1)
		},
			rootGVR: replicaSets, depGVR: pods},
		{name: "job", root: func(t *testing.T, ns string) *unstructured.Unstructured { return job(t, ns, "task") },
			rootGVR: schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, depGVR: pods,
			// Its Pod carries the job-tracking finalizer, which nothing removes in a gone
			// namespace: the Pod is never removed, and the job controller joins the barrier.
			outlivesNamespace: "https://github.com/getloopscale/loop-runtime/issues/1189"},
		{name: "endpointslice", root: func(_ *testing.T, ns string) *unstructured.Unstructured { return selectingService(ns, "web") },
			rootGVR: schema.GroupVersionResource{Version: "v1", Resource: "services"},
			depGVR:  schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}},
		{name: "rollouts", root: func(t *testing.T, ns string) *unstructured.Unstructured { return rollout(t, ns, "canary") },
			rootGVR: schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}, depGVR: replicaSets},
		{name: "keda",
			// The target has no replica: the namespace holds no Pod to wait for.
			setup: func(t *testing.T, ns string) {
				ctx := context.Background()
				if _, err := adminDyn.Resource(deployments).Namespace(ns).
					Create(ctx, workload(t, "apps/v1", "Deployment", ns, "target", 0), metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
				eventually(t, "the target's ReplicaSet", time.Minute, func() bool {
					l, err := adminDyn.Resource(replicaSets).Namespace(ns).List(ctx, metav1.ListOptions{})
					return err == nil && len(l.Items) > 0
				})
			},
			root: func(_ *testing.T, ns string) *unstructured.Unstructured {
				return cronScaledObject(ns, scalebounds.ScaledObjectName("target"), "target")
			},
			rootGVR: schema.GroupVersionResource{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"},
			depGVR:  schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"},
			// KEDA removes its finalizer from the ScaledObject in the reconcile that writes the
			// HPA, so the namespace is not finalized while the CREATE is held (Inferred from
			// controller-runtime never reconciling one key twice at once; observed: the
			// namespace stayed terminating past 20 seconds). Storing the HPA after the
			// namespace is gone needs the API server to go on after KEDA gave up, longer than
			// a webhook can hold a request.
			outlivesNamespace: "the namespace waits for KEDA's own finalizer"},
	}
}

// The workload controllers write outside the barrier. Each one's own CREATE of a dependent,
// held after admission, is stored late in two windows, and must not outlive its root:
//   - while the root is being deleted with foreground propagation, as roots.Deleter deletes
//     (a blocking dependent keeps that deletion going): the dependent is removed while the
//     root waits;
//   - after the root's namespace is gone: the dependent is stored in a namespace that no
//     longer exists, and is removed.
//
// "Removed" is what the proof of absence needs. Who removed it (the garbage collector, or
// the controller itself for the objects it manages) is not told apart here.
func TestLateDependentOfARootIsRemoved(t *testing.T) {
	for _, p := range producers() {
		t.Run(p.name+"/during-foreground-deletion", func(t *testing.T) { lateDuringForeground(t, p) })
		if p.outlivesNamespace == "" {
			t.Run(p.name+"/after-namespace-gone", func(t *testing.T) { lateAfterNamespace(t, p) })
		}
	}
}

// heldDependent creates the root in a new namespace and holds the producer's CREATE of the
// dependent after admission; release lets it go on.
func heldDependent(t *testing.T, p producer, prefix string) (ns string, root *unstructured.Unstructured, held heldRequest, release func()) {
	t.Helper()
	ctx := context.Background()
	ns, err := namespace(ctx, prefix+"-"+p.name, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.setup != nil {
		p.setup(t, ns)
	}
	arrived, release := producerHolds.arm(ns)
	t.Cleanup(release)
	root, err = adminDyn.Resource(p.rootGVR).Namespace(ns).Create(ctx, p.root(t, ns), metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("the root: %v", err)
	}
	within(t, "the "+p.name+" controller's CREATE reaching the hold point", time.Minute, arrived)
	held = producerHolds.last()
	if !namesOwner(held.Owners, root.GetUID()) {
		t.Fatalf("the held CREATE of %s names owners %+v, not the root %s", held.Name, held.Owners, root.GetUID())
	}
	return ns, root, held, release
}

func lateDuringForeground(t *testing.T, p producer) {
	ctx := context.Background()
	ns, root, held, release := heldDependent(t, p, "late-fg")
	roots := adminDyn.Resource(p.rootGVR).Namespace(ns)

	// A dependent with blockOwnerDeletion and a finalizer of the test keeps the root's
	// foreground deletion going.
	blocker := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "blocker", Finalizers: []string{blockerFinalizer},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: root.GetAPIVersion(), Kind: root.GetKind(), Name: root.GetName(),
			UID: root.GetUID(), BlockOwnerDeletion: ptrTo(true)}}}}
	if err := admin.Create(ctx, blocker); err != nil {
		t.Fatal(err)
	}
	letBlockerGo := func() {
		for {
			cm := &corev1.ConfigMap{}
			err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "blocker"}, cm)
			if apierrors.IsNotFound(err) {
				return
			}
			if err == nil {
				cm.Finalizers = slices.DeleteFunc(cm.Finalizers, func(f string) bool { return f == blockerFinalizer })
				err = admin.Update(ctx, cm)
			}
			if err == nil || apierrors.IsNotFound(err) {
				return
			}
			if !apierrors.IsConflict(err) {
				t.Errorf("let the blocking dependent go: %v", err)
				return
			}
		}
	}
	t.Cleanup(letBlockerGo)

	foreground := metav1.DeletePropagationForeground
	uid := root.GetUID()
	if err := roots.Delete(ctx, root.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}, PropagationPolicy: &foreground}); err != nil {
		t.Fatal(err)
	}
	waiting := func() bool {
		r, err := roots.Get(ctx, root.GetName(), metav1.GetOptions{})
		return err == nil && r.GetDeletionTimestamp() != nil && slices.Contains(r.GetFinalizers(), metav1.FinalizerDeleteDependents)
	}
	eventually(t, "the root waiting for its dependents in a foreground deletion", 20*time.Second, waiting)
	events := watchDependent(t, p.depGVR, ns, held.Name)
	release()
	stored(t, events, held)
	if !waiting() {
		t.Fatalf("the root left its foreground deletion before the late %s was stored: the window was not exercised", p.depGVR.Resource)
	}
	// roots.Deleter records the root Gone only once no dependent names it; the dependent
	// stored now must be gone once the root is.
	letBlockerGo()
	eventually(t, "the root gone once its blocking dependent is", 2*time.Minute, func() bool {
		_, err := roots.Get(ctx, root.GetName(), metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})
	removed(t, events, p.depGVR, ns, held, "while its root waited for its dependents")
}

func lateAfterNamespace(t *testing.T, p producer) {
	ctx := context.Background()
	ns, _, held, release := heldDependent(t, p, "late-ns")
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	// The hold point answers within the webhook's 30 seconds.
	waitGone(t, ns, 20*time.Second)
	events := watchDependent(t, p.depGVR, ns, held.Name)
	release()
	stored(t, events, held)
	removed(t, events, p.depGVR, ns, held, "in its gone namespace")
}

// watchDependent watches the object a held CREATE stores, from before its release: an object
// stored in a gone namespace may be deleted before any read sees it.
func watchDependent(t *testing.T, gvr schema.GroupVersionResource, ns, name string) <-chan watch.Event {
	t.Helper()
	w, err := adminDyn.Resource(gvr).Namespace(ns).Watch(context.Background(), metav1.ListOptions{FieldSelector: "metadata.name=" + name})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	return w.ResultChan()
}

// stored waits for the held CREATE to be stored, with the UID it was admitted with.
func stored(t *testing.T, events <-chan watch.Event, held heldRequest) {
	t.Helper()
	timeout := time.After(time.Minute)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("the watch of %s ended before it was stored", held.Name)
			}
			if o, isObj := ev.Object.(*unstructured.Unstructured); isObj && ev.Type == watch.Added && o.GetUID() == held.UID {
				return
			}
		case <-timeout:
			t.Fatalf("the held CREATE of %s (UID %s) was not stored within a minute of its release", held.Name, held.UID)
		}
	}
}

// removed waits for the deletion of the object the held CREATE stored, and says what holds it
// otherwise.
func removed(t *testing.T, events <-chan watch.Event, gvr schema.GroupVersionResource, ns string, held heldRequest, when string) {
	t.Helper()
	timeout := time.After(2 * time.Minute)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("the watch of %s ended before it was removed", held.Name)
			}
			if o, isObj := ev.Object.(*unstructured.Unstructured); isObj && ev.Type == watch.Deleted && o.GetUID() == held.UID {
				return
			}
		case <-timeout:
			o, err := adminDyn.Resource(gvr).Namespace(ns).Get(context.Background(), held.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("the late %s %s (UID %s), stored %s, saw no deletion within two minutes; reading it: %v", gvr.Resource, held.Name, held.UID, when, err)
			}
			t.Fatalf("the late %s %s (UID %s), stored %s, is still there after two minutes: deletionTimestamp %v, finalizers %v, owners %+v",
				gvr.Resource, held.Name, held.UID, when, o.GetDeletionTimestamp(), o.GetFinalizers(), o.GetOwnerReferences())
		}
	}
}

func ptrTo[T any](v T) *T { return &v }

func podTemplate(t *testing.T, app string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"app": app}},
		"spec": map[string]any{
			"terminationGracePeriodSeconds": int64(0),
			"containers": []any{map[string]any{
				"name": "app", "image": backendImage(t), "imagePullPolicy": "Never",
			}},
		},
	}
}

func workload(t *testing.T, apiVersion, kind, ns, name string, replicas int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{
			"replicas": replicas,
			"selector": map[string]any{"matchLabels": map[string]any{"app": name}},
			"template": podTemplate(t, name),
		},
	}}
}

func job(t *testing.T, ns, name string) *unstructured.Unstructured {
	tpl := podTemplate(t, name)
	tpl["spec"].(map[string]any)["restartPolicy"] = "Never"
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec":     map[string]any{"backoffLimit": int64(0), "template": tpl},
	}}
}

func selectingService(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{
			"selector": map[string]any{"app": name},
			"ports":    []any{map[string]any{"name": "http", "port": int64(80), "targetPort": int64(8080)}},
		},
	}}
}

func rollout(t *testing.T, ns, name string) *unstructured.Unstructured {
	r := workload(t, "argoproj.io/v1alpha1", "Rollout", ns, name, 1)
	r.Object["spec"].(map[string]any)["strategy"] = map[string]any{"canary": map[string]any{}}
	return r
}

// cronScaledObject scales target on a cron trigger, which needs no metrics.
func cronScaledObject(ns, name, target string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"name": target},
			"minReplicaCount": int64(0),
			"maxReplicaCount": int64(2),
			"triggers": []any{map[string]any{"type": "cron", "metadata": map[string]any{
				"timezone": "Etc/UTC", "start": "0 0 * * *", "end": "5 0 * * *", "desiredReplicas": "2",
			}}},
		},
	}}
}
