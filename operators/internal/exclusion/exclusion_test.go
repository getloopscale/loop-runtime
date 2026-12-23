// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package exclusion_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/exclusion"
)

// Someone other than the operator tries to put an object in an environment's namespace, and
// to take the namespace out of the environment: both are refused, so the deletion of the
// namespace never takes anything of theirs with it.
func TestForeignObjectIsNeverTouched(t *testing.T) {
	env := environment(t, "foreign")
	ctx := context.Background()
	refused := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), exclusion.WebhookName) {
			t.Fatalf("%s was not refused by the exclusion webhook: %v", what, err)
		}
	}
	refused("a foreign CREATE", intruder.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "theirs"}}))
	if err := operator.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "ours"}}); err != nil {
		t.Fatalf("the operator's CREATE: %v", err)
	}
	ns := &corev1.Namespace{}
	if err := intruder.Get(ctx, client.ObjectKey{Name: env}, ns); err != nil {
		t.Fatal(err)
	}
	unlabeled := ns.DeepCopy()
	delete(unlabeled.Labels, exclusion.ExclusiveLabel)
	refused("removing the label", intruder.Update(ctx, unlabeled))
	moved := ns.DeepCopy()
	moved.Labels[exclusion.ExclusiveLabel] = "another"
	refused("changing the label", intruder.Update(ctx, moved))
	annotated := ns.DeepCopy()
	annotated.Annotations = map[string]string{"note": "other changes stay open"}
	if err := intruder.Update(ctx, annotated); err != nil {
		t.Fatalf("an update that keeps the label: %v", err)
	}
	status := &corev1.Namespace{}
	if err := intruder.Get(ctx, client.ObjectKey{Name: env}, status); err != nil {
		t.Fatal(err)
	}
	delete(status.Labels, exclusion.ExclusiveLabel)
	refused("removing the label through the status", intruder.Status().Update(ctx, status))
	list := &corev1.ConfigMapList{}
	if err := admin.List(ctx, list, client.InNamespace(env)); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Name != "ours" {
		t.Fatalf("the namespace holds %v", list.Items)
	}
}

// An aggregated API is unavailable while the environment is deleted: its group cannot be
// listed, so nothing proves the namespace empty and the environment stays undeleted until the
// API answers again.
func TestNamespaceFinalizesOnlyAfterAFullListing(t *testing.T) {
	env := environment(t, "aggregated")
	ctx := context.Background()
	// An APIService whose Service does not exist: the aggregator marks it unavailable.
	svc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService",
		"metadata": map[string]any{"name": "v1.unavailable.exclusion.test"},
		"spec": map[string]any{"group": "unavailable.exclusion.test", "version": "v1",
			"service":               map[string]any{"namespace": "nowhere", "name": "nothing", "port": int64(443)},
			"insecureSkipTLSVerify": true, "groupPriorityMinimum": int64(1000), "versionPriority": int64(15)},
	}}
	if err := admin.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	removed := false
	remove := func() {
		if removed {
			return
		}
		removed = true
		if err := admin.Delete(ctx, svc); err != nil && !apierrors.IsNotFound(err) {
			t.Error(err)
		}
	}
	t.Cleanup(remove)
	v := verifier(t)
	waitFor(t, "the unavailable group to fail discovery", func() bool {
		_, err := v.Discovery.ServerPreferredNamespacedResources()
		return discovery.IsGroupDiscoveryFailedError(err)
	})
	emptied(t, env)
	err := v.Finish(ctx, writes(), env)
	if !errors.Is(err, barrier.ErrIncompleteListing) {
		t.Fatalf("the environment was finished with a group it could not list: %v", err)
	}
	notDeleted(t, env)
	remove()
	waitFor(t, "discovery to be complete again", func() bool {
		_, err := v.Discovery.ServerPreferredNamespacedResources()
		return err == nil
	})
	if err := v.Finish(ctx, writes(), env); err != nil {
		t.Fatalf("the complete listing found the namespace empty and still: %v", err)
	}
	if r := record(t, env); r.Phase != barrier.PhaseDeleted {
		t.Fatalf("the environment is %s", r.Phase)
	}
}

// Absence needs the namespace terminating and a listing that finds nothing in it.
func TestAbsenceNeedsATerminatingNamespaceListedEmpty(t *testing.T) {
	env := environment(t, "remaining")
	ctx := context.Background()
	v := verifier(t)
	if err := writes().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	// Even with its hold deleted, which its finalizer keeps, an active namespace is no proof.
	controllerDeletesHold(t, env)
	if err := v.Finish(ctx, writes(), env); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("an active namespace counted as absent: %v", err)
	}
	notDeleted(t, env)
	left := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "left"}}
	if err := operator.Create(ctx, left); err != nil {
		t.Fatal(err)
	}
	if err := operator.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, env)
	if err := v.Finish(ctx, writes(), env); !errors.Is(err, barrier.ErrNotAbsent) || !strings.Contains(err.Error(), "configmaps/left") {
		t.Fatalf("a namespace with an object left counted as absent: %v", err)
	}
	notDeleted(t, env)
	if err := admin.Delete(ctx, left); err != nil {
		t.Fatal(err)
	}
	if err := v.Finish(ctx, writes(), env); err != nil {
		t.Fatal(err)
	}
}

// The API discovers every group, but the listing of one resource fails: the listing is
// incomplete, whatever the other resources hold.
func TestFailedListingIsNotAbsence(t *testing.T) {
	env := environment(t, "unlisted")
	ctx := context.Background()
	emptied(t, env)
	v := verifier(t)
	v.Dynamic = failingList{Interface: v.Dynamic, resource: "configmaps"}
	if err := v.Finish(ctx, writes(), env); !errors.Is(err, barrier.ErrIncompleteListing) {
		t.Fatalf("the environment was finished without listing its configmaps: %v", err)
	}
	notDeleted(t, env)
}

// A CREATE admitted while the namespace was active is stored only after the namespace's
// listing went by. The end waits for the drain, so the listing that counts comes after the
// last write is stored.
func TestFinishWaitsForTheDrain(t *testing.T) {
	env := environment(t, "drain")
	ctx := context.Background()
	a := barrier.Attempt{ID: "late-create", Writer: operatorName, Verb: barrier.VerbCreate, Version: "v1", Resource: "configmaps",
		Namespace: env, Name: "late", Generation: 1, UID: "uid-late"}
	if err := writes().Admit(ctx, env, a); err != nil {
		t.Fatal(err)
	}
	if err := operator.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "late"}}); err != nil {
		t.Fatal(err)
	}
	if err := writes().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := operator.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, env)
	// The first listing of configmaps runs before the CREATE is stored: it does not see the
	// object, and the CREATE's answer ends the attempt right after.
	stored := false
	v := verifier(t)
	v.Dynamic = hookedList{Interface: v.Dynamic, after: func(gvr schema.GroupVersionResource, list *unstructured.UnstructuredList) {
		if stored || gvr.Resource != "configmaps" {
			return
		}
		stored = true
		list.Items = nil
		ev, _ := barrier.FromAnswer(a.ID, nil)
		if err := writes().Resolve(ctx, env, ev); err != nil {
			t.Error(err)
		}
	}}
	err := v.Finish(ctx, writes(), env)
	if !errors.Is(err, barrier.ErrNotDrained) {
		t.Fatalf("the end went ahead with a write pending: %v", err)
	}
	notDeleted(t, env)
}

// The record names the namespace of the environment; another namespace labeled for the
// environment is not on it: the end is refused rather than leave it unlisted.
func TestNamespaceNotOnRecordRefusesTheEnd(t *testing.T) {
	env := environment(t, "unrecorded")
	ctx := context.Background()
	extra := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env + "-exec", Labels: map[string]string{exclusion.ExclusiveLabel: env}}}
	if err := operator.Create(ctx, extra); err != nil {
		t.Fatal(err)
	}
	if err := operator.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: extra.Name, Name: "run"}}); err != nil {
		t.Fatal(err)
	}
	emptied(t, env)
	if err := verifier(t).Finish(ctx, writes(), env); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the end left a namespace of the environment unlisted: %v", err)
	}
	notDeleted(t, env)
}

// The listing of a resource comes in pages: one page proves nothing about the next.
func TestPagedListingIsIncomplete(t *testing.T) {
	env := environment(t, "paged")
	emptied(t, env)
	v := verifier(t)
	v.Dynamic = hookedList{Interface: v.Dynamic, paged: true}
	if err := v.Finish(context.Background(), writes(), env); !errors.Is(err, barrier.ErrIncompleteListing) {
		t.Fatalf("a first page counted as the whole listing: %v", err)
	}
	notDeleted(t, env)
}

// The operator wrote to a resource that discovery no longer shows: it is listed anyway, and
// a collection that answers 404 makes the listing incomplete.
func TestRecordedResourceIsListedEvenWhenDiscoveryOmitsIt(t *testing.T) {
	env := environment(t, "recorded")
	ctx := context.Background()
	a := barrier.Attempt{ID: "thing", Writer: operatorName, Verb: barrier.VerbCreate, Group: "gone.exclusion.test", Version: "v1",
		Resource: "things", Namespace: env, Name: "thing", Generation: 1, UID: "uid-thing"}
	if err := writes().Admit(ctx, env, a); err != nil {
		t.Fatal(err)
	}
	ev, _ := barrier.FromAnswer(a.ID, nil)
	if err := writes().Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	emptied(t, env)
	if err := verifier(t).Finish(ctx, writes(), env); !errors.Is(err, barrier.ErrIncompleteListing) {
		t.Fatalf("a resource the operator wrote to went unlisted: %v", err)
	}
	notDeleted(t, env)
}

// Discovery comes back without the core group and without an error: that is not a complete
// list of resources.
func TestDiscoveryWithoutTheCoreGroupIsIncomplete(t *testing.T) {
	env := environment(t, "core")
	emptied(t, env)
	v := verifier(t)
	v.Discovery = withoutCore{v.Discovery}
	if err := v.Finish(context.Background(), writes(), env); !errors.Is(err, barrier.ErrIncompleteListing) {
		t.Fatalf("a discovery without the core group counted as complete: %v", err)
	}
	notDeleted(t, env)
}

// A namespace finalized by force may be gone while an object it held is still stored, and it
// can no longer be listed through its hold: a namespace gone without its release on record
// proves nothing, and the environment is not deleted. The operator creates it again for
// cleanup (#1202), and the environment still waits for that namespace's own proof.
func TestGoneNamespaceWithoutReleaseIsNoProof(t *testing.T) {
	env := environment(t, "forced")
	ctx := context.Background()
	emptied(t, env)
	if err := admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "orphan"}}); err == nil {
		t.Fatal("the API server took an object into a terminating namespace")
	}
	// Force the finalization, as an administrator would with the finalize subresource.
	ns := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: env}, ns); err != nil {
		t.Fatal(err)
	}
	ns.Spec.Finalizers = nil
	if err := admin.SubResource("finalize").Update(ctx, ns); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the namespace to be gone", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: env}, &corev1.Namespace{}))
	})
	if err := verifier(t).Finish(ctx, writes(), env); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("a namespace gone without its release proved the environment absent: %v", err)
	}
	again := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: env}, again); err != nil || again.Labels[barrier.CleanupLabel] != env {
		t.Fatalf("the gone namespace was not created again for cleanup: %v, labels %v", err, again.Labels)
	}
	notDeleted(t, env)
}

// emptied closes the environment and deletes its namespace, playing the namespace controller
// for what is in it: the namespace stays Terminating and empty.
func emptied(t *testing.T, env string) {
	t.Helper()
	ctx := context.Background()
	if err := writes().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := operator.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "ours"}}); err != nil {
		t.Fatal(err)
	}
	if err := operator.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env}}); err != nil {
		t.Fatal(err)
	}
	controllerDeletesHold(t, env)
	if err := admin.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(env)); err != nil {
		t.Fatal(err)
	}
}

func record(t *testing.T, env string) barrier.Record {
	t.Helper()
	r, err := writes().Get(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func notDeleted(t *testing.T, env string) {
	t.Helper()
	if r := record(t, env); r.Phase == barrier.PhaseDeleted {
		t.Fatalf("the environment %s was marked deleted", env)
	}
}

// Someone other than the operator updates an object of an environment to name an owner it did
// not name: the update is refused, as a CREATE would be. The barrier fences only the
// operator's writes and the controllers', so an update that added a dependent by anyone else
// could be stored after its owner, a root, was retired and gone. An update that keeps the
// owners, or drops one (the garbage collector orphaning an object), still goes through.
func TestForeignUpdateThatAddsAnOwnerIsRefused(t *testing.T) {
	env := environment(t, "adopted")
	ctx := context.Background()
	root := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "root-r1"}}
	if err := operator.Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := operator.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "plain"}}); err != nil {
		t.Fatal(err)
	}
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: root.Name, UID: root.UID}
	plain := &corev1.ConfigMap{}
	if err := intruder.Get(ctx, client.ObjectKey{Namespace: env, Name: "plain"}, plain); err != nil {
		t.Fatal(err)
	}
	adopted := plain.DeepCopy()
	adopted.OwnerReferences = []metav1.OwnerReference{owner}
	err := intruder.Update(ctx, adopted)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), exclusion.WebhookName) {
		t.Fatalf("a foreign update that adds an owner was not refused by the exclusion webhook: %v", err)
	}
	patched := plain.DeepCopy()
	patched.OwnerReferences = []metav1.OwnerReference{owner}
	err = intruder.Patch(ctx, patched, client.MergeFrom(plain))
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), exclusion.WebhookName) {
		t.Fatalf("a foreign patch that adds an owner was not refused by the exclusion webhook: %v", err)
	}
	if got := object(t, env, "plain"); len(got.OwnerReferences) != 0 {
		t.Fatalf("the foreign write stored owners %+v", got.OwnerReferences)
	}

	annotated := plain.DeepCopy()
	annotated.Annotations = map[string]string{"note": "an update that adds no owner"}
	if err := intruder.Update(ctx, annotated); err != nil {
		t.Fatalf("a foreign update that adds no owner: %v", err)
	}
	owned := object(t, env, "plain")
	owned.OwnerReferences = []metav1.OwnerReference{owner}
	if err := operator.Update(ctx, owned); err != nil {
		t.Fatalf("the operator's update that adds an owner: %v", err)
	}
	orphaned := object(t, env, "plain")
	orphaned.OwnerReferences = nil
	if err := intruder.Update(ctx, orphaned); err != nil {
		t.Fatalf("a foreign update that drops an owner: %v", err)
	}
}

func object(t *testing.T, env, name string) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: env, Name: name}, cm); err != nil {
		t.Fatal(err)
	}
	return cm
}

// A controller the barrier fences writes in an environment like the operator: the barrier puts
// its writes that add a dependent on record and checks their owners, so the exclusion webhook
// lets them through, CREATE and owner-adding update alike.
func TestFencedControllerWritesLikeTheOperator(t *testing.T) {
	env := environment(t, "issuer")
	ctx := context.Background()
	root := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "tls-r1"}}
	if err := operator.Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: root.Name, UID: root.UID}
	issued := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: "issued"}}
	if err := controller.Create(ctx, issued); err != nil {
		t.Fatalf("the fenced controller's CREATE: %v", err)
	}
	issued.OwnerReferences = []metav1.OwnerReference{owner}
	if err := controller.Update(ctx, issued); err != nil {
		t.Fatalf("the fenced controller's update that adds an owner: %v", err)
	}
}

// The registration sends the webhook every CREATE and only the updates that add an owner.
// With the webhook down, those fail closed, and every other update, an orphaning one
// included, still goes through.
func TestExclusionWebhookSelectsOnlyCreatesAndUpdatesThatAddAnOwner(t *testing.T) {
	ctx := context.Background()
	dead := "https://127.0.0.1:1/"
	hooks := exclusion.Webhooks(admissionregistrationv1.WebhookClientConfig{URL: &dead})
	objects := hooks[0]
	// Only this test's namespace, on top of the selection under test: the webhook of the other
	// tests is up.
	objects.NamespaceSelector.MatchLabels = map[string]string{deadLabel: "true"}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "down-", Labels: map[string]string{deadLabel: "true", exclusion.ExclusiveLabel: "down"}}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	root := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "root-r1"}}
	if err := operator.Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: root.Name, UID: root.UID}
	plain := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "plain"}}
	owned := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: "owned", OwnerReferences: []metav1.OwnerReference{owner}}}
	for _, cm := range []*corev1.ConfigMap{plain, owned} {
		if err := operator.Create(ctx, cm); err != nil {
			t.Fatal(err)
		}
	}
	// The objects exist before the webhook goes down: it fails every CREATE there.
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "exclusion-down-"},
		Webhooks:   []admissionregistrationv1.ValidatingWebhook{objects},
	}
	if err := admin.Create(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), cfg) })
	// The API server picks the configuration up asynchronously.
	failedClosed := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "failed calling webhook") && strings.Contains(err.Error(), objects.Name)
	}
	waitFor(t, "the dead webhook to fail an operator CREATE", func() bool {
		return failedClosed(operator.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, GenerateName: "probe-"}}))
	})
	annotated := object(t, ns.Name, "plain")
	annotated.Annotations = map[string]string{"note": "adds no owner"}
	if err := operator.Update(ctx, annotated); err != nil {
		t.Fatalf("an update that adds no owner went to the webhook: %v", err)
	}
	adopted := object(t, ns.Name, "plain")
	adopted.OwnerReferences = []metav1.OwnerReference{owner}
	if err := operator.Update(ctx, adopted); !failedClosed(err) {
		t.Fatalf("an update that adds an owner did not go to the webhook: %v", err)
	}
	orphaned := object(t, ns.Name, "owned")
	orphaned.OwnerReferences = nil
	if err := operator.Update(ctx, orphaned); err != nil {
		t.Fatalf("an update that drops an owner went to the webhook: %v", err)
	}
}

// The environment label is set when the namespace is created and never changes, for the
// operator and the fenced controllers too. A namespace that became an environment later could
// hold what the guards of an environment refuse at admission (a second ScaledObject, an HPA of
// its own), created before they applied.
func TestEnvironmentLabelIsSetOnlyAtCreation(t *testing.T) {
	ctx := context.Background()
	refused := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), exclusion.WebhookName) {
			t.Fatalf("%s was not refused by the exclusion webhook: %v", what, err)
		}
	}
	plain := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "plain-"}}
	if err := admin.Create(ctx, plain); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), plain) })
	for _, w := range []struct {
		who string
		c   client.Client
	}{{"the operator", operator}, {"a fenced controller", controller}} {
		ns := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: plain.Name}, ns); err != nil {
			t.Fatal(err)
		}
		ns.Labels = map[string]string{exclusion.ExclusiveLabel: plain.Name}
		refused(w.who+" labeling an existing namespace", w.c.Update(ctx, ns))

		env := environment(t, "relabel")
		labeled := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: env}, labeled); err != nil {
			t.Fatal(err)
		}
		moved := labeled.DeepCopy()
		moved.Labels[exclusion.ExclusiveLabel] = "another"
		refused(w.who+" changing the label", w.c.Update(ctx, moved))
		delete(labeled.Labels, exclusion.ExclusiveLabel)
		refused(w.who+" removing the label", w.c.Update(ctx, labeled))

		// An empty value is a label: the webhooks select the environments by the key.
		emptied := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: plain.Name}, emptied); err != nil {
			t.Fatal(err)
		}
		emptied.Labels = map[string]string{exclusion.ExclusiveLabel: ""}
		refused(w.who+" labeling an existing namespace with an empty value", w.c.Update(ctx, emptied))
		refused(w.who+" labeling an existing namespace with an empty value through the status", w.c.Status().Update(ctx, emptied))
	}
	empty := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "empty-", Labels: map[string]string{exclusion.ExclusiveLabel: ""}}}
	if err := operator.Create(ctx, empty); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), empty) })
	delete(empty.Labels, exclusion.ExclusiveLabel)
	refused("the operator removing an empty label", operator.Update(ctx, empty))
}
