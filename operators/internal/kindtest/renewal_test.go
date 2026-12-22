// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package kindtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/retry"
)

// requestRenewal asks cert-manager to issue a Certificate again, as cmctl renew does: the
// Issuing condition set on the Certificate's status. cert-manager writes the same status,
// for a new Certificate within moments of its creation, so a write that lost the race is
// read again and repeated.
func requestRenewal(ctx context.Context, certs dynamic.ResourceInterface, name string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error { return setIssuing(ctx, certs, name) })
}

func setIssuing(ctx context.Context, certs dynamic.ResourceInterface, name string) error {
	crt, err := certs.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	conditions, _, _ := unstructured.NestedSlice(crt.Object, "status", "conditions")
	kept := []any{}
	for _, c := range conditions {
		if m, ok := c.(map[string]any); !ok || m["type"] != "Issuing" {
			kept = append(kept, c)
		}
	}
	kept = append(kept, map[string]any{
		"type": "Issuing", "status": "True", "reason": "ManuallyTriggered",
		"message":            "Certificate re-issuance manually triggered",
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
	})
	if err := unstructured.SetNestedSlice(crt.Object, kept, "status", "conditions"); err != nil {
		return err
	}
	_, err = certs.UpdateStatus(ctx, crt, metav1.UpdateOptions{})
	return err
}

// cert-manager writes a new Certificate's status while the test asks for its renewal (the
// conflict of #1139): the request reads the Certificate again and keeps what cert-manager
// wrote.
func TestRequestRenewalSurvivesCertManagersStatusWrite(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	crt := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"name": "web-copy", "namespace": "ns", "resourceVersion": "1"},
	}}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "CertificateList"}, crt)
	conflicts := 0
	client.PrependReactor("update", "certificates", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" || conflicts > 0 {
			return false, nil, nil
		}
		conflicts++
		// cert-manager's write lands between the test's read and its update.
		current, err := client.Tracker().Get(gvr, "ns", "web-copy")
		if err != nil {
			return true, nil, err
		}
		u := current.(*unstructured.Unstructured).DeepCopy()
		if err := unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": "False"}}, "status", "conditions"); err != nil {
			return true, nil, err
		}
		u.SetResourceVersion("2")
		if err := client.Tracker().Update(gvr, u, "ns"); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(gvr.GroupResource(), "web-copy", fmt.Errorf("the object has been modified"))
	})

	if err := requestRenewal(context.Background(), client.Resource(gvr).Namespace("ns"), "web-copy"); err != nil {
		t.Fatalf("renewal with cert-manager writing the status meanwhile: %v", err)
	}
	got, err := client.Resource(gvr).Namespace("ns").Get(context.Background(), "web-copy", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	conditions, _, _ := unstructured.NestedSlice(got.Object, "status", "conditions")
	statuses := map[any]any{}
	for _, c := range conditions {
		statuses[c.(map[string]any)["type"]] = c.(map[string]any)["status"]
	}
	if len(conditions) != 2 || statuses["Ready"] != "False" || statuses["Issuing"] != "True" {
		t.Fatalf("conditions %v, want cert-manager's Ready=False kept and Issuing=True added", conditions)
	}
}
