// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// In a namespace created again for cleanup, no UPDATE adds a finalizer to what was left under
// its name, through the object or through its status (#1323): the namespace controller would
// wait on it, and the cleanup would never end. A status write that adds none is admitted, so
// the controllers of what is left can still finish with it, and so is the removal of a
// finalizer.
func TestCleanupNamespacesTakeNoNewFinalizer(t *testing.T) {
	ctx := context.Background()
	cs, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	name := fixtureName("cleanup-finalizers")
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"app": "left"}
	left := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: "left", Finalizers: []string{"barrier.test/kept"}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "registry.invalid/app@sha256:" + strings.Repeat("0", 64)}}},
			},
		},
	}
	if _, err := cs.AppsV1().Deployments(name).Create(ctx, left, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	bare := left.DeepCopy()
	bare.Name, bare.Finalizers = "bare", nil
	if _, err := cs.AppsV1().Deployments(name).Create(ctx, bare, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The namespace goes as the namespace controller ends it when something was stored after
	// its last check: finalized, with the Deployment still under its name.
	if err := cs.CoreV1().Namespaces().Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	gone, err := cs.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	gone.Spec.Finalizers = nil
	if _, err := cs.CoreV1().Namespaces().Finalize(ctx, gone, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
		Labels: map[string]string{barrier.CleanupLabel: "finalizers-env"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deployments := cs.AppsV1().Deployments(name)
	current := func() *appsv1.Deployment {
		t.Helper()
		d, err := deployments.Get(ctx, "left", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("the Deployment left under the name: %v", err)
		}
		return d
	}

	d := current()
	d.Finalizers = append(d.Finalizers, "barrier.test/added")
	if _, err := deployments.Update(ctx, d, metav1.UpdateOptions{}); !refusedForCleanup(err) {
		t.Errorf("an UPDATE added a finalizer to an object in a namespace created again for cleanup: %v", err)
	}
	d = current()
	d.Finalizers = append(d.Finalizers, "barrier.test/added")
	if _, err := deployments.UpdateStatus(ctx, d, metav1.UpdateOptions{}); !refusedForCleanup(err) {
		t.Errorf("a status UPDATE added a finalizer to an object in a namespace created again for cleanup: %v", err)
	}
	// A finalizer swapped for another, or held twice, adds one to remove. Through the status,
	// only the finalizers registration is sent them.
	d = current()
	d.Finalizers = []string{"barrier.test/swapped"}
	if _, err := deployments.UpdateStatus(ctx, d, metav1.UpdateOptions{}); !refusedForCleanup(err) {
		t.Errorf("a status UPDATE swapped a finalizer of an object in a namespace created again for cleanup: %v", err)
	}
	d = current()
	d.Finalizers = append(d.Finalizers, d.Finalizers...)
	if _, err := deployments.UpdateStatus(ctx, d, metav1.UpdateOptions{}); !refusedForCleanup(err) {
		t.Errorf("a status UPDATE repeated a finalizer of an object in a namespace created again for cleanup: %v", err)
	}
	// The first finalizer of an object that had none.
	b, err := deployments.Get(ctx, "bare", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b.Finalizers = []string{"barrier.test/first"}
	if _, err := deployments.UpdateStatus(ctx, b, metav1.UpdateOptions{}); !refusedForCleanup(err) {
		t.Errorf("a status UPDATE gave an object its first finalizer in a namespace created again for cleanup: %v", err)
	}
	if got := current().Finalizers; !slices.Equal(got, []string{"barrier.test/kept"}) {
		t.Errorf("the Deployment left under the name holds %v, want only the finalizer it had", got)
	}

	d = current()
	d.Status.ObservedGeneration = d.Generation
	if _, err := deployments.UpdateStatus(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Errorf("a status UPDATE that adds no finalizer was refused in a namespace created again for cleanup: %v", err)
	}
	d = current()
	d.Finalizers = nil
	if _, err := deployments.Update(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Errorf("the removal of a finalizer was refused in a namespace created again for cleanup: %v", err)
	}
}

// refusedForCleanup tells whether the cleanup admission refused a write because its namespace
// was created again for cleanup.
func refusedForCleanup(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "created again for cleanup only")
}
