// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// holdFinalizer keeps a root in deletion while a test writes a late dependent of it.
const holdFinalizer = "kindtest.runtime.getloopscale.com/hold"

// producer is a controller of the cell that derives objects from a root: the dependent it
// writes names the root as owner, by UID.
type producer struct {
	name string
	// user is the user the controller writes as in the kind cell.
	user func(t *testing.T) string
	// root makes the root in ns; setup, when set, makes what the root needs first.
	root    func(t *testing.T, ns string) *unstructured.Unstructured
	setup   func(t *testing.T, ns string)
	rootGVR schema.GroupVersionResource
	depGVR  schema.GroupVersionResource
}

// The workload controllers do not go through the barrier. A dependent one of them stores
// late, while its root is being deleted with foreground propagation (as roots.Deleter deletes)
// or after the root is gone, still names the root by UID, and the garbage collector removes
// it: the first through the foreground deletion, the second as a dependent whose owner is
// absent. The late dependent is a copy of the one the controller wrote, owner references
// included, written as the controller's user. A ConfigMap written beside it, with no owner,
// stays: the namespace is not being emptied by something else.
func TestLateDependentOfARootIsCollected(t *testing.T) {
	kubeController := func(name string) func(*testing.T) string {
		return func(*testing.T) string { return "system:serviceaccount:kube-system:" + name }
	}
	producers := []producer{
		{name: "deployment", user: kubeController("deployment-controller"),
			root: func(t *testing.T, ns string) *unstructured.Unstructured {
				return workload(t, "apps/v1", "Deployment", ns, "web")
			},
			rootGVR: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			depGVR:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}},
		{name: "job", user: kubeController("job-controller"),
			root:    func(t *testing.T, ns string) *unstructured.Unstructured { return job(t, ns, "task") },
			rootGVR: schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"},
			depGVR:  schema.GroupVersionResource{Version: "v1", Resource: "pods"}},
		{name: "endpointslice", user: kubeController("endpointslice-controller"),
			root:    func(_ *testing.T, ns string) *unstructured.Unstructured { return selectingService(ns, "web") },
			rootGVR: schema.GroupVersionResource{Version: "v1", Resource: "services"},
			depGVR:  schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}},
		{name: "rollouts", user: controllerUser("argo-rollouts", "argo-rollouts"),
			root:    func(t *testing.T, ns string) *unstructured.Unstructured { return rollout(t, ns, "canary") },
			rootGVR: schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"},
			depGVR:  schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}},
		{name: "keda", user: controllerUser("keda", "keda-operator"),
			setup: func(t *testing.T, ns string) {
				if _, err := adminDyn.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace(ns).
					Create(context.Background(), workload(t, "apps/v1", "Deployment", ns, "target"), metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			},
			root: func(_ *testing.T, ns string) *unstructured.Unstructured {
				return cronScaledObject(ns, "scaler", "target")
			},
			rootGVR: schema.GroupVersionResource{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"},
			depGVR:  schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}},
	}
	for _, p := range producers {
		t.Run(p.name, func(t *testing.T) { lateDependentIsCollected(t, p) })
	}
}

func lateDependentIsCollected(t *testing.T, p producer) {
	ctx := context.Background()
	ns, err := namespace(ctx, "late-"+p.name, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.setup != nil {
		p.setup(t, ns)
	}
	roots := adminDyn.Resource(p.rootGVR).Namespace(ns)
	root, err := roots.Create(ctx, p.root(t, ns), metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("the root: %v", err)
	}
	written := ownedBy(t, p.depGVR, ns, root.GetUID(), 2*time.Minute)
	t.Logf("%s wrote %s %s naming %s %s as owner", p.name, p.depGVR.Resource, written.GetName(), root.GetKind(), root.GetName())
	producerWrites := dynamicAs(t, p.user(t)).Resource(p.depGVR).Namespace(ns)

	// While the root is being deleted with foreground propagation.
	root = setFinalizers(t, roots, root.GetName(), func(f []string) []string { return append(f, holdFinalizer) })
	foreground := metav1.DeletePropagationForeground
	uid := root.GetUID()
	if err := roots.Delete(ctx, root.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}, PropagationPolicy: &foreground}); err != nil {
		t.Fatal(err)
	}
	during := lateCopy(written, "during")
	if _, err := producerWrites.Create(ctx, during, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the late dependent written as %s while the root is deleted: %v", p.user(t), err)
	}
	control := unowned(t, ns, "control-during")
	collected(t, p.depGVR, ns, during.GetName(), "while its root is deleted with foreground propagation")
	stays(t, ns, control)
	setFinalizers(t, roots, root.GetName(), func(f []string) []string {
		return slices.DeleteFunc(f, func(name string) bool { return name == holdFinalizer })
	})
	rootGone(t, roots, root.GetName())

	// After the root is gone.
	after := lateCopy(written, "after")
	if _, err := producerWrites.Create(ctx, after, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the late dependent written as %s after the root is gone: %v", p.user(t), err)
	}
	control = unowned(t, ns, "control-after")
	collected(t, p.depGVR, ns, after.GetName(), "after its root is gone")
	stays(t, ns, control)
}

// controllerUser is the user a controller of the cell writes as: the ServiceAccount its
// Deployment runs.
func controllerUser(namespace, deployment string) func(*testing.T) string {
	return func(t *testing.T) string {
		t.Helper()
		d := &appsv1.Deployment{}
		if err := admin.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: deployment}, d); err != nil {
			t.Fatal(err)
		}
		if d.Spec.Template.Spec.ServiceAccountName == "" {
			t.Fatalf("the controller %s/%s names no ServiceAccount", namespace, deployment)
		}
		return "system:serviceaccount:" + namespace + ":" + d.Spec.Template.Spec.ServiceAccountName
	}
}

// dynamicAs is a dynamic client that writes as a ServiceAccount's user.
func dynamicAs(t *testing.T, user string) dynamic.Interface {
	t.Helper()
	ns := strings.Split(user, ":")[2]
	cfg := rest.CopyConfig(adminCfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"}}
	d, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// ownedBy waits for the object of gvr in ns that names uid as owner.
func ownedBy(t *testing.T, gvr schema.GroupVersionResource, ns string, uid types.UID, wait time.Duration) *unstructured.Unstructured {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		list, err := adminDyn.Resource(gvr).Namespace(ns).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range list.Items {
			for _, ref := range list.Items[i].GetOwnerReferences() {
				if ref.UID == uid {
					return &list.Items[i]
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s in %s names %v as owner within %s", gvr.Resource, ns, uid, wait)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// lateCopy is the dependent a controller wrote, under another name, as the controller would
// store it late: the same owner references, labels and content.
func lateCopy(written *unstructured.Unstructured, suffix string) *unstructured.Unstructured {
	late := &unstructured.Unstructured{Object: map[string]any{}}
	for k, v := range written.Object {
		if k != "metadata" && k != "status" {
			late.Object[k] = v
		}
	}
	late = late.DeepCopy()
	unstructured.RemoveNestedField(late.Object, "spec", "nodeName")
	late.SetName(written.GetName() + "-late-" + suffix)
	late.SetNamespace(written.GetNamespace())
	late.SetLabels(written.GetLabels())
	late.SetOwnerReferences(written.GetOwnerReferences())
	return late
}

func unowned(t *testing.T, ns, name string) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	if err := admin.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	return cm
}

// collected waits until the garbage collector has deleted the late dependent.
func collected(t *testing.T, gvr schema.GroupVersionResource, ns, name, when string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		_, err := adminDyn.Resource(gvr).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the %s %s written %s was not collected within two minutes", gvr.Resource, name, when)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func stays(t *testing.T, ns string, control *corev1.ConfigMap) {
	t.Helper()
	if err := admin.Get(context.Background(), client.ObjectKeyFromObject(control), &corev1.ConfigMap{}); err != nil {
		t.Fatalf("the ConfigMap %s/%s with no owner did not stay: %v", ns, control.Name, err)
	}
}

// setFinalizers changes the root's finalizers, read again after each conflict: the root's
// controller updates it too.
func setFinalizers(t *testing.T, roots dynamic.ResourceInterface, name string, change func([]string) []string) *unstructured.Unstructured {
	t.Helper()
	ctx := context.Background()
	for {
		root, err := roots.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		root.SetFinalizers(change(root.GetFinalizers()))
		updated, err := roots.Update(ctx, root, metav1.UpdateOptions{})
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
}

func rootGone(t *testing.T, roots dynamic.ResourceInterface, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		_, err := roots.Get(context.Background(), name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the root %s was not deleted within two minutes of its release", name)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func podTemplate(t *testing.T, app string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"app": app}},
		"spec": map[string]any{"containers": []any{map[string]any{
			"name": "app", "image": backendImage(t), "imagePullPolicy": "Never",
		}}},
	}
}

func workload(t *testing.T, apiVersion, kind, ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{
			"replicas": int64(1),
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
	r := workload(t, "argoproj.io/v1alpha1", "Rollout", ns, name)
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
			"minReplicaCount": int64(1),
			"maxReplicaCount": int64(2),
			"triggers": []any{map[string]any{"type": "cron", "metadata": map[string]any{
				"timezone": "Etc/UTC", "start": "0 0 * * *", "end": "5 0 * * *", "desiredReplicas": "2",
			}}},
		},
	}}
}
