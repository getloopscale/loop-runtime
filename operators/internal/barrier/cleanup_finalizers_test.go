// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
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
	// A core resource with a status: the finalizers registration is sent every group's writes.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: "left"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "registry.invalid/app@sha256:" + strings.Repeat("0", 64)}}}}
	if _, err := cs.CoreV1().Pods(name).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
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
	p, err := cs.CoreV1().Pods(name).Get(ctx, "left", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p.Finalizers = []string{"barrier.test/first"}
	if _, err := cs.CoreV1().Pods(name).UpdateStatus(ctx, p, metav1.UpdateOptions{}); !refusedForCleanup(err) {
		t.Errorf("a Pod's status UPDATE gave it its first finalizer in a namespace created again for cleanup: %v", err)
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

// The handler refuses a write through a subresource in a namespace created again for cleanup
// only when it adds a finalizer, counting each one (#1323): the finalizers registration sends
// some that add none, when the lists are too long to count in its conditions, and the status
// writes of what was left there must pass.
func TestCleanupAdmissionRefusesASubresourceWriteOnlyWhenItAddsAFinalizer(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop-production", Labels: map[string]string{barrier.CleanupLabel: "shop"}}}
	a := barrier.CleanupAdmission{Operator: operatorName, Namespaces: returning{ns}}
	long := make([]string, 40)
	for i := range long {
		long[i] = "example.com/f" + strings.Repeat("x", i)
	}
	update := func(sub string, old, obj []string, generation int64) *admissionv1.AdmissionRequest {
		t.Helper()
		raw := func(f []string, g int64) []byte {
			d := appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
				ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "left", Finalizers: f}, Status: appsv1.DeploymentStatus{ObservedGeneration: g}}
			b, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		r := &admissionv1.AdmissionRequest{UID: "write", Operation: admissionv1.Update, Namespace: ns.Name, Name: "left", SubResource: sub,
			Resource: metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}}
		r.OldObject.Raw, r.Object.Raw = raw(old, 1), raw(obj, generation)
		return r
	}
	reversed := slices.Clone(long)
	slices.Reverse(reversed)
	for _, c := range []struct {
		name  string
		req   *admissionv1.AdmissionRequest
		allow bool
	}{
		{"a status write that changes no finalizer", update("status", long, long, 2), true},
		{"a status write that removes a finalizer", update("status", long, long[:39], 2), true},
		{"a status write that reorders the finalizers", update("status", long, reversed, 2), true},
		{"a status write that adds a finalizer", update("status", long, append(slices.Clone(long), "example.com/new"), 2), false},
		{"a status write that swaps two finalizers for one other", update("status", []string{"a", "b"}, []string{"c"}, 2), false},
		{"a status write that holds a finalizer once more", update("status", []string{"a", "b", "c"}, []string{"a", "a"}, 2), false},
		{"a status write that gives the first finalizer", update("status", nil, []string{"a"}, 2), false},
		{"an UPDATE of the object that changes more than its finalizers", update("", long, long, 2), false},
	} {
		if got := a.Decide(context.Background(), c.req); got.Allowed != c.allow {
			t.Errorf("%s: allowed %t, want %t (%v)", c.name, got.Allowed, c.allow, got.Result)
		}
	}
}

// The cleanup admission's server reads a review as large as the API server sends (#1323). A
// ConfigMap of 800 KB whose values are all '<' takes six times that in the review's JSON, twice
// (the object and the old object). The finalizers registration sends the removal of the 33rd
// of its finalizers, outside any namespace marked for cleanup, and the server must admit it,
// not refuse a review it found too large.
func TestCleanupAdmissionReadsTheLargestReviewTheAPIServerSends(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop-production"}}
	h, err := barrier.CleanupAdmission{Operator: operatorName, Record: &barrier.Store{}, Namespaces: returning{ns}}.Handler()
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]string{}
	for i := range 8 {
		data[fmt.Sprintf("v%d", i)] = strings.Repeat("<", 100000)
	}
	finalizers := make([]string, 33)
	for i := range finalizers {
		finalizers[i] = fmt.Sprintf("example.com/f%02d", i)
	}
	raw := func(f []string) []byte {
		b, err := json.Marshal(corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
			ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "large", Finalizers: f}, Data: data})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	req := &admissionv1.AdmissionRequest{UID: "large", Operation: admissionv1.Update, Namespace: ns.Name, Name: "large",
		Resource: metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"}}
	req.OldObject.Raw, req.Object.Raw = raw(finalizers), raw(finalizers[:32])
	body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) <= 8<<20 {
		t.Fatalf("the review takes %d bytes, want more than 8 MiB for the case", len(body))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/cleanup", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("a review of %d bytes: HTTP %d, %s", len(body), rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	var out admissionv1.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Response == nil || !out.Response.Allowed {
		t.Fatalf("the removal of a finalizer of a large ConfigMap was not admitted: %v, %+v", err, out.Response)
	}
}
