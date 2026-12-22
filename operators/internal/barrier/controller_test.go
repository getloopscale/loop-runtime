// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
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

	free := noEnvironment(t, noEnvironmentPrefix)
	outside := configMap(free, "outside")
	outside.OwnerReferences = []metav1.OwnerReference{owner}
	if err := controllerClient(t).Create(ctx, outside); err != nil {
		t.Fatalf("the controller's write outside the environments: %v", err)
	}
	err = operatorClient(t).Create(ctx, configMap(free, "outside-operator"))
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "belongs to no environment") {
		t.Fatalf("the operator's write outside the environments was not refused: %v", err)
	}
}

// When the barrier cannot tell the environment of a namespace, the controller's write that
// names an owner is refused: it may be an environment's, and passing it would let a dependent
// of a retired root be stored.
func TestControllerWriteIsRefusedWhenTheEnvironmentIsUnknown(t *testing.T) {
	ns := noEnvironment(t, unknownEnvironmentPrefix)
	cm := configMap(ns, "unknown")
	cm.OwnerReferences = []metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "tls-r1", UID: "certificate-uid"}}
	err := controllerClient(t).Create(context.Background(), cm)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "cannot tell the environment") {
		t.Fatalf("the controller's write in a namespace of unknown environment was not refused: %v", err)
	}
}

// noEnvironment creates a namespace the barrier fences, named from prefix, that belongs to
// no environment.
func noEnvironment(t *testing.T, prefix string) string {
	t.Helper()
	// It carries the environment label, so the controllers' writes reach the barrier, which
	// finds no environment (or cannot tell one) for it.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix, Labels: map[string]string{testLabel: "true", barrier.EnvironmentLabel: "none"}}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

// Only a controller's write that adds a dependent is fenced: a CREATE that names an owner, or
// an update that names an owner its object did not. A write that names no owner (cert-manager's
// Events, which expire without a DELETE) passes, and so does an update of a dependent that
// keeps its owners: an apply that changes nothing moves no resourceVersion, so no read could
// ever end it, and once the owner goes the garbage collector deletes the object, which an
// update in flight can then no longer store.
func TestControllerWriteThatAddsNoDependentPasses(t *testing.T) {
	env := environment(t, "ownerless")
	ctx := context.Background()
	c := controllerClient(t)
	if err := c.Create(ctx, configMap(env, "event")); err != nil {
		t.Fatalf("the controller's write without an owner: %v", err)
	}
	if pending := record(t, env).Pending; len(pending) != 0 {
		t.Fatalf("the controller's write without an owner is on record: %+v", pending)
	}
	owned := configMap(env, "owned")
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "tls-r1", UID: "certificate-uid"}}
	if err := c.Create(ctx, owned); err != nil {
		t.Fatal(err)
	}
	ev, ok := barrier.FromRead(pendingFor(t, env, "owned")[0], owned)
	if !ok {
		t.Fatal("the stored object does not end its CREATE")
	}
	if err := (&barrier.Store{Client: admin, Namespace: platformNamespace}).Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	owned.Data = map[string]string{"renewed": "true"}
	if err := c.Update(ctx, owned); err != nil {
		t.Fatalf("the controller's update that keeps the owners: %v", err)
	}
	if pending := record(t, env).Pending; len(pending) != 0 {
		t.Fatalf("the controller's update that keeps the owners is on record: %+v", pending)
	}
	event := &corev1.ConfigMap{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: env, Name: "event"}, event); err != nil {
		t.Fatal(err)
	}
	event.OwnerReferences = owned.OwnerReferences
	if err := c.Update(ctx, event); err != nil {
		t.Fatalf("the controller's update that adds an owner: %v", err)
	}
	if len(pendingFor(t, env, "event")) != 1 {
		t.Fatalf("the controller's update that adds an owner is not on record: %+v", record(t, env).Pending)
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

// The registration of the controllers' webhook sends the barrier only the writes that add a
// dependent in an environment's namespace. With the barrier down, those fail closed, and every
// other write of the controller (an Event, an update that keeps its owners, a write outside the
// environments) still goes through.
func TestControllerWebhookSelectsOnlyWritesThatAddADependent(t *testing.T) {
	ctx := context.Background()
	dead := "https://127.0.0.1:1/barrier"
	w := barrier.ControllerWebhook(admissionregistrationv1.WebhookClientConfig{URL: &dead}, []string{controllerName})
	// Only this test's namespaces, on top of the selection under test: the barrier of the
	// other tests is up.
	w.NamespaceSelector.MatchLabels = map[string]string{deadLabel: "true"}
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "barrier-down-"},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{w},
	}
	if err := admin.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), cfg) })
	inside := labelled(t, map[string]string{deadLabel: "true", barrier.EnvironmentLabel: "down"})
	outside := labelled(t, map[string]string{deadLabel: "true"})
	owner := metav1.OwnerReference{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "tls-r1", UID: "certificate-uid"}
	c := controllerClient(t)

	// The API server picks the configuration up asynchronously.
	waitFor(t, "the controllers' webhook to fail a dependent's CREATE", func() bool {
		cm := configMap(inside, "dependent")
		cm.OwnerReferences = []metav1.OwnerReference{owner}
		err := c.Create(ctx, cm)
		if err == nil {
			_ = admin.Delete(ctx, cm)
		}
		return err != nil && strings.Contains(err.Error(), barrier.ControllersWebhookName)
	})

	if err := c.Create(ctx, configMap(inside, "event")); err != nil {
		t.Fatalf("a write naming no owner went to the barrier: %v", err)
	}
	away := configMap(outside, "away")
	away.OwnerReferences = []metav1.OwnerReference{owner}
	if err := c.Create(ctx, away); err != nil {
		t.Fatalf("a write outside the environments went to the barrier: %v", err)
	}
	kept := configMap(inside, "kept")
	kept.OwnerReferences = []metav1.OwnerReference{owner}
	if err := admin.Create(ctx, kept); err != nil {
		t.Fatal(err)
	}
	kept.Data = map[string]string{"renewed": "true"}
	if err := c.Update(ctx, kept); err != nil {
		t.Fatalf("an update that keeps its owners went to the barrier: %v", err)
	}
	event := &corev1.ConfigMap{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: inside, Name: "event"}, event); err != nil {
		t.Fatal(err)
	}
	event.OwnerReferences = []metav1.OwnerReference{owner}
	if err := c.Update(ctx, event); err == nil || !strings.Contains(err.Error(), barrier.ControllersWebhookName) {
		t.Fatalf("an update that adds an owner did not go to the barrier: %v", err)
	}
}

// labelled creates a namespace with labels and none of the barrier's test label.
func labelled(t *testing.T, labels map[string]string) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "labelled-", Labels: labels}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}
