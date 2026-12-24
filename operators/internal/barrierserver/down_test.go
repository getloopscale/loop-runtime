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
	"github.com/getloopscale/loop-runtime/operators/internal/exclusion"
)

// A barrier that is down refuses every CREATE in a tenant's namespace and none in the cell's
// platform namespaces (#1407). The registrations that read no label tell the platform's
// namespaces by name, so a namespace of a tenant is refused whatever its labels, and the
// cell's controllers go on creating their pods while the barrier comes back. The registrations
// point at a listener that drops every connection, and a real API server decides.
//
// The cleanup registrations go in first and alone: a tenant's refusal then comes from them,
// not from the exclusion, which also fails closed in a labelled namespace. The others follow,
// and the platform's namespaces must still take their CREATEs with every registration in force.
func TestABarrierDownRefusesOnlyTheTenantsCreates(t *testing.T) {
	// A server that is down: it accepts each connection and closes it at once. It holds its
	// port for the whole test, so nothing else can answer there.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	cfg := barrierserver.Config{
		Operator:         "system:serviceaccount:loop-runtime-system:loop-runtime-delivery-operator",
		SystemCreators:   barrier.SystemCreators,
		Namespace:        "loop-runtime-system",
		ExemptNamespaces: []string{"cert-manager", "cosign-system", "traefik", "monitoring"},
	}
	regs, err := barrierserver.Registrations(cfg, func(path string) admissionregistrationv1.WebhookClientConfig {
		url := "https://" + l.Addr().String() + path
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
	const (
		labelled   = "loop-runtime-acme-shop-production"
		unlabelled = "loop-runtime-acme-shop-staging"
		// An exempt namespace marked as an environment's: only the exclusion, which reads
		// the label, is sent its CREATEs. A refusal there shows the exclusion in force.
		probe = "cosign-system"
	)
	namespaces := map[string]map[string]string{
		"traefik":             nil,
		"monitoring":          nil,
		"loop-runtime-system": nil,
		// A tenant's namespace, with the environment's label and without: the cleanup
		// registrations read no label.
		labelled:   {barrier.EnvironmentLabel: "acme-shop-production"},
		unlabelled: nil,
		probe:      {exclusion.ExclusiveLabel: "probe"},
	}
	for name, labels := range namespaces {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
			t.Fatal(err)
		}
	}

	create := func(ns string) error {
		return admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, GenerateName: "write-"}})
	}
	// refusedBy is nil when a CREATE in ns is refused because the webhook hook cannot be
	// called.
	refusedBy := func(ns, hook string) error {
		err := create(ns)
		if err == nil || !strings.Contains(err.Error(), "failed calling webhook \""+hook+"\"") {
			return fmt.Errorf("a CREATE in %s answered %v, want a refusal for %s, which cannot be called", ns, err, hook)
		}
		return nil
	}
	// The API server reads its registrations through one watch, in the order they were
	// written: the first refusal for one shows it, and every registration written before it,
	// in force. The wait is for that watch, never a decision.
	inForce := func(ns, hook string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for err := refusedBy(ns, hook); err != nil; err = refusedBy(ns, hook) {
			if time.Now().After(deadline) {
				t.Fatalf("not in force after 30s: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	platform := func(stage string) {
		t.Helper()
		for _, ns := range []string{"traefik", "monitoring", "default", "kube-system", "loop-runtime-system"} {
			if err := create(ns); err != nil {
				t.Errorf("%s: a CREATE in the platform namespace %s was refused while the barrier is down: %v", stage, ns, err)
			}
		}
	}

	creates := "creates." + barrier.CleanupWebhookName
	var rest []admissionregistrationv1.ValidatingWebhookConfiguration
	for i := range regs {
		if regs[i].Name == barrierserver.CleanupConfiguration {
			if err := admin.Create(ctx, &regs[i]); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if regs[i].Name != barrierserver.ExclusionConfiguration {
			rest = append(rest, regs[i])
		}
	}
	inForce(unlabelled, creates)
	if err := refusedBy(labelled, creates); err != nil {
		t.Errorf("the cleanup registrations alone: %v", err)
	}
	platform("the cleanup registrations alone")

	// The exclusion goes in last, and its refusal in the probe shows every one in force.
	for i := range regs {
		if regs[i].Name == barrierserver.ExclusionConfiguration {
			rest = append(rest, regs[i])
		}
	}
	for i := range rest {
		if err := admin.Create(ctx, &rest[i]); err != nil {
			t.Fatal(err)
		}
	}
	inForce(probe, "objects."+exclusion.WebhookName)
	for _, ns := range []string{labelled, unlabelled} {
		if err := create(ns); err == nil {
			t.Errorf("every registration: a CREATE in the tenant namespace %s was admitted while the barrier is down", ns)
		}
	}
	platform("every registration")
}
