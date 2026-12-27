// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellrouting_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/cellrouting"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/operatortest"
)

const (
	registryWriterAccount = "loop-runtime-cell-registry-writer"
	tokenRole             = "loop-runtime-cell-registry-writer-token"
)

// TestRegistryWriterRenewsItsOwnTokenAndNoOther: on a cell with the admission policies chart,
// the registry writer, authenticated with its bound token, is issued its next token by the
// TokenRequest API, and is refused a token of any other ServiceAccount.
func TestRegistryWriterRenewsItsOwnTokenAndNoOther(t *testing.T) {
	testEnv := &envtest.Environment{BinaryAssetsDirectory: operatortest.BinaryAssetsDirectory()}
	cfg, err := envtestguard.Start(testEnv)
	if err != nil {
		t.Fatalf("envtest start: %v", err)
	}
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("envtest stop: %v", err)
		}
	})
	admin, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ns := constants.NamespacePlatformSystem
	mustCreateAll(ctx, t, admin,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: registryWriterAccount, Namespace: ns}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "loop-runtime-ctrl-runtime", Namespace: ns}},
	)
	chart := filepath.Join(celltest.ChartsDir(), "loop-runtime-admission-policies")
	applied := 0
	for _, obj := range celltest.HelmTemplate(t, "loop-runtime-admission-policies", chart) {
		if obj.GetName() == tokenRole && (obj.GetKind() == "Role" || obj.GetKind() == "RoleBinding") {
			mustCreateAll(ctx, t, admin, obj)
			applied++
		}
	}
	if applied != 2 {
		t.Fatalf("the chart renders %d of the Role and RoleBinding %s, want both", applied, tokenRole)
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	seconds := int64(cellrouting.RegistryWriterTokenLifetime / time.Second)
	first, err := cs.CoreV1().ServiceAccounts(ns).CreateToken(ctx, registryWriterAccount,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("the bootstrap's first token: %v", err)
	}
	writer := rest.AnonymousClientConfig(cfg)
	writer.BearerToken = first.Status.Token

	issuer := cellrouting.TokenRequestIssuer{}
	var next string
	// The RoleBinding takes effect once the API server's authorizer has seen it.
	deadline := time.Now().Add(30 * time.Second)
	for {
		next, err = issuer.Issue(ctx, writer, ns, registryWriterAccount, cellrouting.RegistryWriterTokenLifetime)
		if err == nil || !apierrors.IsForbidden(err) || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("the registry writer renews its own token: %v", err)
	}
	if next == "" || next == first.Status.Token {
		t.Fatalf("the renewal issued %q, want a new token", next)
	}
	writer.BearerToken = next
	if _, err := issuer.Issue(ctx, writer, ns, registryWriterAccount, cellrouting.RegistryWriterTokenLifetime); err != nil {
		t.Errorf("the renewed token renews again: %v", err)
	}
	_, err = issuer.Issue(ctx, writer, ns, "loop-runtime-ctrl-runtime", cellrouting.RegistryWriterTokenLifetime)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "serviceaccounts/token") {
		t.Errorf("the registry writer asks for a token of loop-runtime-ctrl-runtime: %v, want Forbidden", err)
	}
}

func mustCreateAll(ctx context.Context, t *testing.T, c client.Client, objs ...client.Object) {
	t.Helper()
	for _, obj := range objs {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
	}
}
