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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/barrierserver"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/exclusion"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// A barrier that is down refuses every CREATE in a tenant's namespace and none in the cell's
// platform namespaces (#1407). The registrations that read no label tell the platform's
// namespaces by name, so a namespace of a tenant is refused whatever its labels, and the
// cell's controllers go on creating their pods while the barrier comes back. The registrations
// point at a listener that drops every connection, and a real API server decides.
//
// Each configuration goes into an API server of its own, alone, and is shown in force by a
// CREATE only it refuses: nothing else can refuse there, and no claim about the order the API
// server reads its configurations in is needed. With one in force, the platform's namespaces
// take the CREATEs of the admin and of a system creator, as the cell's controllers' go on.
// The operator's are not among them: every write of the operator goes through the fence and
// waits for the barrier, in a platform namespace too. The API server
// calls validating webhooks in parallel and refuses when any one does, so what each
// configuration admits alone, all of them admit together.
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
	const operatorName = "system:serviceaccount:loop-runtime-system:loop-runtime-delivery-operator"
	systemCreator := barrier.SystemCreators[1]
	cfg := barrierserver.Config{
		Operator:         operatorName,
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
	const (
		labelled   = "loop-runtime-acme-shop-production"
		unlabelled = "loop-runtime-acme-shop-staging"
		// An exempt namespace marked as an environment's: of the CREATEs below, only the
		// exclusion's, which reads the label, is sent there.
		probe = "cosign-system"
	)
	platformNamespaces := []string{"traefik", "monitoring", "default", "kube-system", "loop-runtime-system"}
	configMap := func(ns string) client.Object {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, GenerateName: "write-"}}
	}
	deployment := func(ns string) client.Object {
		labels := map[string]string{"app": "write"}
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, GenerateName: "write-"}, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "x"}}}},
		}}
	}

	for _, c := range []struct {
		configuration string
		// in force: who writes what, where, and the webhook that refuses it.
		as, hook, ns string
		obj          func(string) client.Object
		// tenants are the namespaces whose admin CREATE this configuration alone refuses.
		tenants []string
	}{
		{barrierserver.CleanupConfiguration, "admin", "creates." + barrier.CleanupWebhookName, unlabelled, configMap, []string{labelled, unlabelled}},
		{barrierserver.BarrierConfiguration, "operator", barrier.WebhookName, labelled, configMap, nil},
		{barrierserver.ExclusionConfiguration, "admin", "objects." + exclusion.WebhookName, probe, configMap, []string{labelled}},
		{barrierserver.ScaleGuardConfiguration, "admin", scalebounds.WebhookName, labelled, deployment, nil},
	} {
		t.Run(c.configuration, func(t *testing.T) {
			env := &envtest.Environment{}
			restCfg, err := envtestguard.Start(env)
			if err != nil {
				t.Fatalf("start envtest: %v", err)
			}
			t.Cleanup(func() { _ = env.Stop() })
			clients := map[string]client.Client{}
			if clients["admin"], err = client.New(restCfg, client.Options{}); err != nil {
				t.Fatal(err)
			}
			for who, name := range map[string]string{"operator": operatorName, "system creator": systemCreator} {
				u, err := env.AddUser(envtest.User{Name: name, Groups: []string{"system:masters"}}, restCfg)
				if err != nil {
					t.Fatal(err)
				}
				if clients[who], err = client.New(u.Config(), client.Options{}); err != nil {
					t.Fatal(err)
				}
			}
			ctx := context.Background()
			for name, labels := range map[string]map[string]string{
				"traefik": nil, "monitoring": nil, "loop-runtime-system": nil,
				// A tenant's namespace, with the environment's label and without: the
				// cleanup registrations read no label.
				labelled: {barrier.EnvironmentLabel: "acme-shop-production"}, unlabelled: nil,
				probe: {exclusion.ExclusiveLabel: "probe"},
			} {
				if err := clients["admin"].Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
					t.Fatal(err)
				}
			}
			found := false
			for i := range regs {
				if regs[i].Name == c.configuration {
					found = true
					if err := clients["admin"].Create(ctx, &regs[i]); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !found {
				t.Fatalf("no configuration %s", c.configuration)
			}
			// refusedBy is nil when the CREATE is refused because hook cannot be called.
			refusedBy := func(who, ns, hook string, obj func(string) client.Object) error {
				err := clients[who].Create(ctx, obj(ns))
				if err == nil || !strings.Contains(err.Error(), "failed calling webhook \""+hook+"\"") {
					return fmt.Errorf("a CREATE by the %s in %s answered %v, want a refusal for %s, which cannot be called", who, ns, err, hook)
				}
				return nil
			}
			// The wait is for the API server to read the configuration, never a decision.
			deadline := time.Now().Add(30 * time.Second)
			for err := refusedBy(c.as, c.ns, c.hook, c.obj); err != nil; err = refusedBy(c.as, c.ns, c.hook, c.obj) {
				if time.Now().After(deadline) {
					t.Fatalf("not in force after 30s: %v", err)
				}
				time.Sleep(50 * time.Millisecond)
			}
			for _, ns := range c.tenants {
				if err := refusedBy("admin", ns, c.hook, configMap); err != nil {
					t.Error(err)
				}
			}
			for _, ns := range platformNamespaces {
				for _, w := range []struct {
					who string
					obj func(string) client.Object
				}{{"admin", configMap}, {"admin", deployment}, {"system creator", configMap}} {
					if err := clients[w.who].Create(ctx, w.obj(ns)); err != nil {
						t.Errorf("a CREATE by the %s in the platform namespace %s was refused while the barrier is down: %v", w.who, ns, err)
					}
				}
			}
			// The operator writes nowhere past the fence but in the namespace of the records.
			if c.configuration == barrierserver.BarrierConfiguration {
				for _, ns := range []string{"traefik", "kube-system"} {
					if err := refusedBy("operator", ns, barrier.WebhookName, configMap); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
}
