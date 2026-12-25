// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platform

import (
	"context"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// bearerTokenKubeconfig authenticates with a bearer token, which an Argo CD cluster Secret carries.
const bearerTokenKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://cell-1.example.com
    insecure-skip-tls-verify: true
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user:
    token: scoped-token
`

func shardedCredential(shard *int32) *loopruntimev1.ClusterCredential {
	return &loopruntimev1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: "cell-1", Namespace: "loop-runtime-system"},
		Spec: loopruntimev1.ClusterCredentialSpec{
			ClusterName: "cell-1", APIServer: "https://cell-1.example.com", CellID: "cell-1",
			SecretRef:   loopruntimev1.SecretReference{Name: "cell-1-kubeconfig", Namespace: "loop-runtime-system"},
			Scope:       loopruntimev1.CredentialScope{ArgoCD: true},
			TLS:         loopruntimev1.ClusterTLSConfig{Insecure: true},
			ArgoCDShard: shard,
		},
	}
}

// secretWrites counts the writes that reach the API server for Secrets.
func secretWrites(t *testing.T, writes *atomic.Int32) client.Client {
	t.Helper()
	count := func(obj client.Object) {
		if _, ok := obj.(*corev1.Secret); ok {
			writes.Add(1)
		}
	}
	return interceptor.NewClient(fake.NewClientBuilder().WithScheme(bootstrapScheme(t)).Build(), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			count(obj)
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			count(obj)
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			count(obj)
			return c.Patch(ctx, obj, p, opts...)
		},
	})
}

// Argo CD's controllers recompute which of them owns a cluster on every update of its
// Secret. A reconcile that rewrites an unchanged Secret moved cell-1 to a shard no
// controller took, and no Application on cell-1 was reconciled again (#1002).
func TestTheArgoCDClusterSecretIsWrittenOnlyWhenItsContentChanges(t *testing.T) {
	var writes atomic.Int32
	shard := int32(2)
	r := &ClusterCredentialReconciler{Client: secretWrites(t, &writes), ArgoCDNamespace: "argocd"}
	ctx := context.Background()

	for range 3 {
		if err := r.reconcileArgoCDClusterSecret(ctx, shardedCredential(&shard), []byte(bearerTokenKubeconfig)); err != nil {
			t.Fatalf("reconcileArgoCDClusterSecret: %v", err)
		}
	}
	if got := writes.Load(); got != 1 {
		t.Errorf("3 reconciles of an unchanged credential wrote the Argo CD cluster Secret %d times, want 1", got)
	}

	other := int32(0)
	if err := r.reconcileArgoCDClusterSecret(ctx, shardedCredential(&other), []byte(bearerTokenKubeconfig)); err != nil {
		t.Fatalf("reconcileArgoCDClusterSecret with a new shard: %v", err)
	}
	if got := writes.Load(); got != 2 {
		t.Errorf("a changed shard wrote the Secret %d times in all, want 2", got)
	}
}

// A cluster whose credential names a shard is pinned to it: Argo CD reads the Secret's
// `shard` key before any sharding algorithm, so every controller agrees on the owner.
func TestTheArgoCDClusterSecretCarriesTheCredentialsShard(t *testing.T) {
	var writes atomic.Int32
	c := secretWrites(t, &writes)
	r := &ClusterCredentialReconciler{Client: c, ArgoCDNamespace: "argocd"}
	ctx := context.Background()
	shard := int32(2)
	if err := r.reconcileArgoCDClusterSecret(ctx, shardedCredential(&shard), []byte(bearerTokenKubeconfig)); err != nil {
		t.Fatalf("reconcileArgoCDClusterSecret: %v", err)
	}
	var got corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "argocd", Name: "cluster-cell-1"}, &got); err != nil {
		t.Fatalf("get the cluster Secret: %v", err)
	}
	if s := string(got.Data["shard"]); s != "2" {
		t.Errorf("shard = %q, want 2", s)
	}
	if s := string(got.Data["server"]); s != "https://cell-1.example.com" {
		t.Errorf("server = %q", s)
	}

	if err := r.reconcileArgoCDClusterSecret(ctx, shardedCredential(nil), []byte(bearerTokenKubeconfig)); err != nil {
		t.Fatalf("reconcileArgoCDClusterSecret without a shard: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "argocd", Name: "cluster-cell-1"}, &got); err != nil {
		t.Fatalf("get the cluster Secret: %v", err)
	}
	if _, ok := got.Data["shard"]; ok {
		t.Errorf("a credential with no shard left shard %q in the Secret", got.Data["shard"])
	}
}
