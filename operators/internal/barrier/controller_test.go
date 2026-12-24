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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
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
	if err := (&barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}).Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}

	if err := (&barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}).Close(ctx, env); err != nil {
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
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: fixturePrefix() + prefix, Labels: map[string]string{testLabel: fixtureID, barrier.EnvironmentLabel: "none"}}}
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
	if err := (&barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}).Resolve(ctx, env, ev); err != nil {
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
	w.NamespaceSelector.MatchLabels = map[string]string{deadLabel: fixtureID}
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{GenerateName: fixturePrefix() + "barrier-down-"},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{w},
	}
	if err := admin.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), cfg) })
	inside := labelled(t, map[string]string{deadLabel: fixtureID, barrier.EnvironmentLabel: "down"})
	outside := labelled(t, map[string]string{deadLabel: fixtureID})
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
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: fixturePrefix() + "labelled-", Labels: labels}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

// cert-manager sends a CREATE again when its cache has not seen its earlier one: the second
// passes admission, goes on record under its own admission UID and is answered 409. No read
// ever ends it, since the object at that name carries the first CREATE's UID. The audit event
// of its request names the attempt the barrier admitted, and its definite end (409) ends it.
func TestDuplicateControllerCreateEndsOnTheAuditLog(t *testing.T) {
	env := environment(t, "duplicate")
	ctx := context.Background()
	owned := func() *corev1.ConfigMap {
		cm := configMap(env, "tls-r1-1")
		cm.OwnerReferences = []metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "tls-r1", UID: "certificate-uid"}}
		return cm
	}
	first := owned()
	if err := controllerClient(t).Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	err := controllerClient(t).Create(ctx, owned())
	if !apierrors.IsAlreadyExists(err) {
		t.Fatalf("the second CREATE: %v, want AlreadyExists", err)
	}
	if n := len(pendingFor(t, env, "tls-r1-1")); n != 2 {
		t.Fatalf("%d attempts on record for tls-r1-1, want both CREATEs: %+v", n, record(t, env).Pending)
	}
	if err := controllerClient(t).Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the DELETE to end the first CREATE", func() bool { return len(pendingFor(t, env, "tls-r1-1")) == 1 })
	open, err := writer(t, env).ResolvePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the refused CREATE stays pending: %+v", open)
	}
}

// cert-manager deletes the Secret of a Certificate's next private key once the certificate
// is issued. When the deletions webhook misses that DELETE (it ignores its own failures), no
// read can end the CREATE: the object is gone. The audit log holds the CREATE's definite end,
// under the attempt the barrier admitted, and ends it.
func TestControllerCreateWhoseDeletionWasMissedEndsOnTheAuditLog(t *testing.T) {
	env := environment(t, "missed")
	ctx := context.Background()
	cm := configMap(env, "next-key")
	cm.OwnerReferences = []metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "tls-r1", UID: "certificate-uid"}}
	if err := controllerClient(t).Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	blind.Store(env, true)
	if err := controllerClient(t).Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if len(pendingFor(t, env, "next-key")) != 1 {
		t.Fatalf("the CREATE is not pending once its DELETE went unseen: %+v", record(t, env).Pending)
	}
	w := writer(t, env)
	w.Audit = nil // the audit log is not available yet
	open, err := w.ResolvePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 {
		t.Fatalf("the CREATE ended without the audit log: %+v", open)
	}
	w.Audit = auditLog()
	if open, err = w.ResolvePending(ctx); err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the audit log did not end the CREATE: %+v", open)
	}
}

// cert-manager writes a Secret by server-side apply. An apply that finds no object is admitted
// as a CREATE; when another writer stores the name first, the API server retries the same
// request as an update of that object, which is admitted again. Both admissions are on
// record, the CREATE under a UID no object will ever carry. The audit event of the request
// names both attempts, and its end ends the CREATE; the moved resourceVersion ends the update.
func TestApplyThatLosesTheRaceForItsNameEndsBothAttempts(t *testing.T) {
	env := environment(t, "race")
	ctx := context.Background()
	reached, release := holdCreate(t, "raced")
	dyn, err := dynamic.NewForConfig(controllerCfg)
	if err != nil {
		t.Fatal(err)
	}
	apply := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "raced", "namespace": env, "ownerReferences": []any{map[string]any{
			"apiVersion": "cert-manager.io/v1", "kind": "Certificate", "name": "tls-r1", "uid": "certificate-uid"}}},
		"data": map[string]any{"tls.crt": "issued"},
	}}
	applied := make(chan error, 1)
	go func() {
		_, err := dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(env).
			Apply(ctx, "raced", apply, metav1.ApplyOptions{FieldManager: "cert-manager-certificates-issuing", Force: true})
		applied <- err
	}()
	wait(t, "the apply's CREATE to reach the hold", reached)
	// The API server calls the validating webhooks in parallel: the barrier may record the
	// CREATE after the hold was reached.
	waitFor(t, "the barrier to record the held CREATE", func() bool { return len(pendingFor(t, env, "raced")) == 1 })
	// The request is still in flight: its audit events carry no end, and it stays pending.
	open, err := writer(t, env).ResolvePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Verb != barrier.VerbCreate {
		t.Fatalf("the held CREATE is not the one attempt left pending: %+v", open)
	}
	if err := admin.Create(ctx, configMap(env, "raced")); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-applied; err != nil {
		t.Fatalf("the apply that lost the race for its name: %v", err)
	}
	pending := pendingFor(t, env, "raced")
	verbs := map[barrier.Verb]int{}
	for _, a := range pending {
		verbs[a.Verb]++
	}
	if verbs[barrier.VerbCreate] != 1 || verbs[barrier.VerbUpdate] != 1 {
		t.Fatalf("the apply put %+v on record, want its CREATE and its update", pending)
	}
	// The request's end names both admissions, each under its own key: the update would end
	// on its moved resourceVersion anyway, so the audit event is read here.
	var request string
	for _, a := range pending {
		events, err := auditLog().Annotated(ctx, barrier.ControllerAuditAnnotation(a.ID))
		if err != nil {
			t.Fatal(err)
		}
		var ends []barrier.AuditEvent
		for _, ev := range events {
			if ev.Stage == barrier.StageResponseComplete && ev.Annotations[barrier.ControllerAuditAnnotation(a.ID)] == a.ID {
				ends = append(ends, ev)
			}
		}
		if len(ends) != 1 || (request != "" && ends[0].AuditID != request) {
			t.Fatalf("the %s attempt %s is named by %+v, want the one end of the apply's request", a.Verb, a.ID, ends)
		}
		request = ends[0].AuditID
	}
	if open, err = writer(t, env).ResolvePending(ctx); err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the apply's attempts stay pending: %+v", open)
	}
}
