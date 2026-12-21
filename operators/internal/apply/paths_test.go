// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Codex on #1074: the old route must keep serving until the new path is verified and the
// promotion is persisted (plan section 6.2). A new Service without ready endpoints on the
// port it targets stops the change before the route is written or the decision recorded.
func TestPathChangeStopsBeforeTheRouteWhileTheNewPathIsNotReady(t *testing.T) {
	ctx := context.Background()
	a, c := pruneFixture(t, nil, nil)
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "env", Name: "web-5679"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(5679)}}},
	}
	if err := c.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: "env", Name: "web-5679-x", Labels: map[string]string{discoveryv1.LabelServiceName: "web-5679"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Port: ptr.To[int32](5679)}},
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.9"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)}}},
	}
	if err := c.Create(ctx, slice); err != nil {
		t.Fatal(err)
	}
	route := &unstructured.Unstructured{}
	route.SetAPIVersion("traefik.io/v1alpha1")
	route.SetKind("IngressRoute")
	route.SetNamespace("env")
	route.SetName("web")
	probed := false
	pc := PathChange{
		Key:      "web",
		Services: []string{"web-5679"},
		Route:    Desired{Object: route},
		Probe:    func(context.Context) error { probed = true; return nil },
	}
	if err := a.ChangePath(ctx, pc); !errors.Is(err, ErrPathNotReady) {
		t.Fatalf("err = %v, want ErrPathNotReady", err)
	}
	if step, ok, err := a.Journal.Value(ctx, "path.web"); err != nil || ok {
		t.Fatalf("promotion recorded as %q (%v) for an unready path", step, err)
	}
	if probed {
		t.Fatal("the route was probed, so it was written")
	}
	got := route.DeepCopy()
	if err := c.Get(ctx, client.ObjectKeyFromObject(route), got); err == nil {
		t.Fatal("the route was written for an unready path")
	}

	// Ready, but on a port the Service does not target.
	slice.Ports = []discoveryv1.EndpointPort{{Port: ptr.To[int32](5678)}}
	slice.Endpoints[0].Conditions.Ready = ptr.To(true)
	if err := c.Update(ctx, slice); err != nil {
		t.Fatal(err)
	}
	if err := a.ChangePath(ctx, pc); !errors.Is(err, ErrPathNotReady) {
		t.Fatalf("endpoints ready on another port: err = %v, want ErrPathNotReady", err)
	}
}
