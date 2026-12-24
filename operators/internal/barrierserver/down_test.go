// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrierserver_test

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/barrierserver"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
)

// A barrier that is down refuses every CREATE in a tenant's namespace and none in the cell's
// platform namespaces (#1407). The registrations that read no label tell the platform's
// namespaces by name, so a namespace of a tenant is refused whatever its labels, and the
// cell's controllers go on creating their pods while the barrier comes back. The registrations
// here point at a port nothing listens on, and a real API server decides.
func TestABarrierDownRefusesOnlyTheTenantsCreates(t *testing.T) {
	// A port that was free and is closed again: every call to it is refused.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := barrierserver.Config{
		Operator:         "system:serviceaccount:loop-runtime-system:loop-runtime-delivery-operator",
		SystemCreators:   barrier.SystemCreators,
		Namespace:        "loop-runtime-system",
		ExemptNamespaces: []string{"cert-manager", "cosign-system", "traefik", "monitoring"},
	}
	regs, err := barrierserver.Registrations(cfg, func(path string) admissionregistrationv1.WebhookClientConfig {
		url := "https://" + closed + path
		return admissionregistrationv1.WebhookClientConfig{URL: &url}
	})
	if err != nil {
		t.Fatal(err)
	}

	env := &envtest.Environment{}
	restCfg, err := envtestguard.Start(env)
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	admin, err := client.New(restCfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	namespaces := map[string]map[string]string{
		"traefik":             nil,
		"monitoring":          nil,
		"loop-runtime-system": nil,
		// A tenant's namespace, with the environment's label and without: the registrations
		// read no label.
		"loop-runtime-acme-shop-production": {barrier.EnvironmentLabel: "acme-shop-production"},
		"loop-runtime-acme-shop-staging":    nil,
	}
	for name, labels := range namespaces {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
			t.Fatal(err)
		}
	}
	// The registrations go in last: a barrier down would refuse the namespaces' own
	// ServiceAccounts first, which this test does not need.
	for i := range regs {
		if err := admin.Create(ctx, &regs[i]); err != nil {
			t.Fatal(err)
		}
	}

	create := func(ns string) error {
		return admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, GenerateName: "write-"}})
	}
	// The API server reads its registrations from a cache: the first refusal in a tenant's
	// namespace is the barrier's registrations in force, and the controls below are read
	// after it.
	refused := func(ns string) error {
		err := create(ns)
		if err == nil || !strings.Contains(err.Error(), "failed calling webhook") {
			return fmt.Errorf("a CREATE in %s answered %v, want a refusal for a webhook that cannot be called", ns, err)
		}
		return nil
	}
	deadline := time.Now().Add(30 * time.Second)
	for err := refused("loop-runtime-acme-shop-production"); err != nil; err = refused("loop-runtime-acme-shop-production") {
		if time.Now().After(deadline) {
			t.Fatalf("the registrations are not in force after 30s: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := refused("loop-runtime-acme-shop-staging"); err != nil {
		t.Error(err)
	}
	for _, ns := range []string{"traefik", "monitoring", "kube-system", "loop-runtime-system"} {
		if err := create(ns); err != nil {
			t.Errorf("a CREATE in the platform namespace %s was refused while the barrier is down: %v", ns, err)
		}
	}
}
