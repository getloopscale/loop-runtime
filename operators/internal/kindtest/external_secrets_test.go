//go:build kind

// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package kindtest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

var (
	externalSecrets     = schema.GroupVersionResource{Group: "external-secrets.io", Version: "v1", Resource: "externalsecrets"}
	clusterSecretStores = schema.GroupVersionResource{Group: "external-secrets.io", Version: "v1", Resource: "clustersecretstores"}
)

// External Secrets writes the Secret of an ExternalSecret into an environment's namespace, an
// object that names the ExternalSecret as owner, as cert-manager writes a Certificate's. Unfenced,
// it could store one after the barrier closed, and so after the proof that the environment's
// namespaces are empty. The barrier fences it: once the environment's record is closed, the
// barrier refuses the Secret it syncs again, which is never stored.
func TestExternalSecretsCannotWriteAfterTheBarrierCloses(t *testing.T) {
	ctx := context.Background()
	env := "eso-" + runID
	ns, err := namespace(ctx, "eso", env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, env, 1, ns); err != nil {
		t.Fatal(err)
	}
	store := "kindtest-fake-" + runID
	fake := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "external-secrets.io/v1",
		"kind":       "ClusterSecretStore",
		"metadata":   map[string]any{"name": store},
		"spec": map[string]any{"provider": map[string]any{"fake": map[string]any{
			"data": []any{map[string]any{"key": "token", "value": "synced"}},
		}}},
	}}
	if _, err := adminDyn.Resource(clusterSecretStores).Create(ctx, fake, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the ClusterSecretStore: %v", err)
	}
	t.Cleanup(func() {
		_ = adminDyn.Resource(clusterSecretStores).Delete(context.Background(), store, metav1.DeleteOptions{})
	})
	// The platform writes ExternalSecrets, not the operator: as the administrator here.
	es := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "external-secrets.io/v1",
		"kind":       "ExternalSecret",
		"metadata":   map[string]any{"namespace": ns, "name": "synced"},
		"spec": map[string]any{
			"refreshInterval": "1s",
			"secretStoreRef":  map[string]any{"kind": "ClusterSecretStore", "name": store},
			"target":          map[string]any{"name": "synced"},
			"data":            []any{map[string]any{"secretKey": "token", "remoteRef": map[string]any{"key": "token"}}},
		},
	}}
	created, err := adminDyn.Resource(externalSecrets).Namespace(ns).Create(ctx, es, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("the ExternalSecret: %v", err)
	}

	// While the barrier is open, External Secrets stores the Secret, naming the ExternalSecret.
	secret := &corev1.Secret{}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "synced"}, secret)
		if err == nil {
			break
		}
		if !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("External Secrets did not store Secret %s/synced within two minutes while the barrier was open: %s", ns, conditionsOf(t, ns))
		}
		time.Sleep(time.Second)
	}
	if !namesOwner(secret.OwnerReferences, created.GetUID()) {
		t.Fatalf("Secret %s/synced does not name the ExternalSecret %s as owner: %+v", ns, created.GetUID(), secret.OwnerReferences)
	}

	// Closed, the barrier refuses the Secret External Secrets writes again. Only refusals
	// given after the close, because the record is closed, count.
	closed := controllerAnswers.count()
	if err := writes().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Minute)
	for {
		err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "synced"}, &corev1.Secret{})
		if err == nil {
			t.Fatalf("External Secrets stored Secret %s/synced again after the barrier closed", ns)
		}
		if !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		if refused, ok := controllerAnswers.refusedSince(closed, ns, "synced"); ok && strings.Contains(refused.Message, barrier.ErrClosed.Error()) {
			t.Logf("the barrier refused External Secrets' %s of Secret %s/synced: %s", refused.Operation, ns, refused.Message)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("External Secrets neither stored Secret %s/synced again nor had a write of it refused by the barrier within two minutes: %s", ns, conditionsOf(t, ns))
		}
		time.Sleep(time.Second)
	}
}

// conditionsOf prints the conditions of the ExternalSecret synced in ns.
func conditionsOf(t *testing.T, ns string) string {
	t.Helper()
	es, err := adminDyn.Resource(externalSecrets).Namespace(ns).Get(context.Background(), "synced", metav1.GetOptions{})
	if err != nil {
		return err.Error()
	}
	conditions, _, _ := unstructured.NestedSlice(es.Object, "status", "conditions")
	var out []string
	for _, c := range conditions {
		m, _ := c.(map[string]any)
		out = append(out, fmt.Sprintf("%v=%v (%v: %v)", m["type"], m["status"], m["reason"], m["message"]))
	}
	return strings.Join(out, "; ")
}
