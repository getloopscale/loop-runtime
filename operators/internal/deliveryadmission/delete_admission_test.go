// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

// TestPoliciesThatReadObjectAdmitADelete deletes, on an API server that runs the chart's
// policies, one object of each kind that the policies reading `object` match: the release
// policy, which matches DELETE and guards its reads of `object`, and the registry and CRD
// forward-only policies, which match only CREATE and UPDATE. On a DELETE `object` is null, so
// an unguarded read raises an evaluation error, and under failurePolicy Fail that refuses
// every delete. The vap-delete-guardrail gate flags these policies by text (#1924); this is
// the API server's own answer.
func TestPoliciesThatReadObjectAdmitADelete(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	c.awaitRegistryPolicies(t)
	installCRDForwardOnly(t, c)
	ctx := context.Background()

	ns := c.namespace(t, "shop-delete-probe", tenantA, 1, loopruntimev1.NamespaceRoleApp)

	// The release carries labels and annotations, which the policy's metadataBytes variable
	// reads from `object` without a guard of its own.
	r := release(ns.Name, "r1", tenantA, 1, 1)
	r.Labels = map[string]string{"app.kubernetes.io/name": "shop-api"}
	r.Annotations = map[string]string{"runtime.getloopscale.com/note": "delete probe"}
	mustCreate(t, c.agent, r)
	// loop-runtime-delivery-records-deletion refuses, by an explicit rule, every delete of a
	// release but the namespace controller's, and the namespace controller is outside the
	// release policy. So the release policy decides a DELETE alone only once that binding is
	// gone; the refusal below names the policy that refused, so an evaluation error of the
	// release policy fails here with its name.
	expectPolicy(t, "an administrator deletes a release in a live namespace", c.admin.Delete(ctx, r, client.DryRunAll),
		"loop-runtime-delivery-records-deletion", "Only the namespace controller deletes")
	recordsDeletion := &unstructured.Unstructured{}
	recordsDeletion.SetAPIVersion("admissionregistration.k8s.io/v1")
	recordsDeletion.SetKind("ValidatingAdmissionPolicyBinding")
	recordsDeletion.SetName("loop-runtime-delivery-records-deletion")
	if err := c.admin.Delete(ctx, recordsDeletion); err != nil {
		t.Fatal(err)
	}
	var last error
	deadline := time.Now().Add(30 * time.Second)
	for {
		last = c.admin.Delete(ctx, r, client.DryRunAll)
		if last == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	expectAllowed(t, "the release policy alone decides an administrator's delete of a release", last)
	expectAllowed(t, "an administrator deletes a release", c.admin.Delete(ctx, r))

	sa := &corev1.ServiceAccount{
		ObjectMeta:                   metav1.ObjectMeta{Name: testProfile.ServiceAccountName, Namespace: ns.Name},
		AutomountServiceAccountToken: ptr(false),
	}
	mustCreate(t, c.registry, sa)
	expectAllowed(t, "an administrator deletes the app ServiceAccount", c.admin.Delete(ctx, sa))

	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "deny-all", Namespace: ns.Name},
		Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}},
	}
	mustCreate(t, c.registry, np)
	expectAllowed(t, "an administrator deletes the deny-all NetworkPolicy", c.admin.Delete(ctx, np))

	param := &loopruntimev1.CellEnvironment{}
	if err := c.admin.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: loopruntimev1.CellEnvironmentParameterName}, param); err != nil {
		t.Fatal(err)
	}
	expectAllowed(t, "an administrator deletes the namespace's CellEnvironment", c.admin.Delete(ctx, param))

	expectAllowed(t, "an administrator deletes a delivery namespace", c.admin.Delete(ctx, ns))

	crd := probeCRD()
	mustCreate(t, c.admin, crd)
	expectAllowed(t, "an administrator deletes a runtime.getloopscale.com CRD", c.admin.Delete(ctx, crd))
}

// installCRDForwardOnly installs the CRD forward-only policy, which the cell's delivery
// contract leaves out, and waits until its binding refuses a probe.
func installCRDForwardOnly(t *testing.T, c *cell) {
	t.Helper()
	objs := celltest.HelmTemplate(t, "admission-policies",
		filepath.Join(celltest.ChartsDir(), "loop-runtime-admission-policies"),
		"--set", "vaps.crdForwardOnly=true", "--show-only", "templates/vap-crd-forward-only.yaml")
	if len(objs) == 0 {
		t.Fatal("the chart rendered no CRD forward-only policy")
	}
	for _, obj := range objs {
		mustCreate(t, c.admin, obj)
	}
	celltest.AwaitBindings(t, c.cell, objs)
}

// probeCRD is a CRD of the runtime.getloopscale.com group that nothing else uses. It is
// unstructured: the test clients' scheme does not carry apiextensions.
func probeCRD() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata": map[string]any{
			"name":        "deleteprobes.runtime.getloopscale.com",
			"annotations": map[string]any{"runtime.getloopscale.com/schema-generation": "1"},
		},
		"spec": map[string]any{
			"group": "runtime.getloopscale.com",
			"scope": "Namespaced",
			"names": map[string]any{"plural": "deleteprobes", "singular": "deleteprobe", "kind": "DeleteProbe", "listKind": "DeleteProbeList"},
			"versions": []any{map[string]any{
				"name": "v1", "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object"}},
			}},
		},
	}}
}
