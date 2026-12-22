// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

func controllerClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(controllerCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A controller writes in an environment the way cert-manager writes the Secret of a
// Certificate: with no attempt of its own, and naming an owner. The barrier puts the write on
// record as a controller's attempt, with its owners, under the request's UID; once the
// environment closes, such writes are refused like the operator's. A controller's write that
// names no owner adds no dependent and passes, as do its writes outside the environments.
func TestControllerWritesAreFencedInEnvironments(t *testing.T) {
	env := environment(t, "controller")
	ctx := context.Background()
	cm := configMap(env, "issued")
	owner := metav1.OwnerReference{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "tls-r1", UID: "certificate-uid"}
	cm.OwnerReferences = []metav1.OwnerReference{owner}
	if err := controllerClient(t).Create(ctx, cm); err != nil {
		t.Fatalf("the controller's write in an open environment: %v", err)
	}
	pending := pendingFor(t, env, "issued")
	if len(pending) != 1 {
		t.Fatalf("the controller's write is not on record: %+v", record(t, env).Pending)
	}
	a := pending[0]
	want := []barrier.OwnerRef{{APIVersion: owner.APIVersion, Name: owner.Name, UID: owner.UID}}
	if !a.Controller || a.Writer != controllerName || a.Verb != barrier.VerbCreate || a.UID != cm.UID ||
		len(a.Owners) != 1 || a.Owners[0] != want[0] {
		t.Fatalf("the controller's attempt is %+v, want a controller CREATE of UID %s by %s owned by %+v", a, cm.UID, controllerName, want)
	}
	ev, ok := barrier.FromRead(a, cm)
	if !ok {
		t.Fatalf("the stored object does not end the controller's attempt %+v", a)
	}
	if err := (&barrier.Store{Client: admin, Namespace: platformNamespace}).Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}

	if err := (&barrier.Store{Client: admin, Namespace: platformNamespace}).Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	late := configMap(env, "late")
	late.OwnerReferences = []metav1.OwnerReference{owner}
	err := controllerClient(t).Create(ctx, late)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), barrier.WebhookName) {
		t.Fatalf("the controller's write in a closed environment was not refused by the barrier: %v", err)
	}

	free := noEnvironment(t)
	if err := controllerClient(t).Create(ctx, configMap(free, "outside")); err != nil {
		t.Fatalf("the controller's write outside the environments: %v", err)
	}
	err = operatorClient(t).Create(ctx, configMap(free, "outside-operator"))
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "belongs to no environment") {
		t.Fatalf("the operator's write outside the environments was not refused: %v", err)
	}
}

// noEnvironment creates a namespace the barrier fences that belongs to no environment.
func noEnvironment(t *testing.T) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: noEnvironmentPrefix, Labels: map[string]string{testLabel: "true"}}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

// A controller's write that names no owner (cert-manager's Events) is not fenced: it adds no
// dependent to a root, and an Event expires without a DELETE, which would leave its attempt
// pending for good.
func TestControllerWriteWithoutOwnerPasses(t *testing.T) {
	env := environment(t, "ownerless")
	if err := controllerClient(t).Create(context.Background(), configMap(env, "event")); err != nil {
		t.Fatalf("the controller's write without an owner: %v", err)
	}
	if pending := record(t, env).Pending; len(pending) != 0 {
		t.Fatalf("the controller's write without an owner is on record: %+v", pending)
	}
}

// cert-manager creates the Secret of a Certificate's next private key and deletes it once the
// certificate is issued, so the read that would end its CREATE finds nothing. The DELETE's
// admission carries the stored object: its UID is the one the CREATE recorded, which proves
// the CREATE was stored and ends it.
func TestDeletionOfTheObjectEndsItsCreate(t *testing.T) {
	env := environment(t, "deleted")
	ctx := context.Background()
	cm := configMap(env, "next-key")
	cm.OwnerReferences = []metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "tls-r1", UID: "certificate-uid"}}
	other := configMap(env, "issued")
	other.OwnerReferences = cm.OwnerReferences
	for _, obj := range []*corev1.ConfigMap{cm, other} {
		if err := controllerClient(t).Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		if len(pendingFor(t, env, obj.Name)) != 1 {
			t.Fatalf("the controller's CREATE of %s is not on record: %+v", obj.Name, record(t, env).Pending)
		}
	}
	if err := controllerClient(t).Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the DELETE of next-key to end its CREATE", func() bool { return len(pendingFor(t, env, "next-key")) == 0 })
	if len(pendingFor(t, env, "issued")) != 1 {
		t.Fatalf("the DELETE of next-key ended the CREATE of another object: %+v", record(t, env).Pending)
	}
}
