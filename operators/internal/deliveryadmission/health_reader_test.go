// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
)

// The cell operator reads a server's health with the RBAC the chart gives it, in a delivery
// namespace, through the policies its writes pass: the dry-run apply of its Deployment
// included (health.Reader).
func TestOperatorReadsAServersHealth(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "shop-health", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	const fieldOwner = "loop-cell-operator"
	obj, err := k8sruntime.DefaultUnstructuredConverter.ToUnstructured(deployment(ns.Name, "web", tenantA, digestImage, nil))
	if err != nil {
		t.Fatal(err)
	}
	applied := &unstructured.Unstructured{Object: obj}
	applied.SetAPIVersion("apps/v1")
	applied.SetKind("Deployment")
	unstructured.RemoveNestedField(applied.Object, "status")
	unstructured.RemoveNestedField(applied.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(applied.Object, "spec", "template", "metadata", "creationTimestamp")
	if err := c.operator.Apply(ctx, client.ApplyConfigurationFromUnstructured(applied.DeepCopy()), client.FieldOwner(fieldOwner)); err != nil {
		t.Fatalf("the operator applies its Deployment: %v", err)
	}
	labels := applied.GetLabels()
	mustCreate(t, c.operator, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "web", Labels: labels},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Name: "http", Port: 80}}}})
	mustCreate(t, c.admin, &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Namespace: ns.Name, Name: "web-x", Labels: map[string]string{discoveryv1.LabelServiceName: "web"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}}},
	})
	release := health.Release{Environment: "env-a", Epoch: 1, Revision: 1}
	obs, err := health.Reader{Client: c.operator, FieldOwner: fieldOwner}.Read(ctx,
		health.Target{Namespace: ns.Name, Deployment: "web", Service: "web", Release: release, Applied: applied})
	if err != nil {
		t.Fatalf("the cell operator cannot read a server's health: %v", err)
	}
	if obs.Deployment == nil || obs.Service == nil || len(obs.EndpointSlices) != 1 || obs.Evidence.TemplateApplied != release || !obs.Stable {
		t.Fatalf("the cell operator read: Deployment %v, Service %v, %d slices, template applied for %v, stable %v",
			obs.Deployment != nil, obs.Service != nil, len(obs.EndpointSlices), obs.Evidence.TemplateApplied, obs.Stable)
	}
}
