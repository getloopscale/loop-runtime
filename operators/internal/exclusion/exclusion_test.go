// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package exclusion_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
	err := v.Finish(ctx, writes(), env, env)
	if !errors.Is(err, exclusion.ErrIncompleteListing) {
		t.Fatalf("the environment was finished with a group it could not list: %v", err)
	}
	notDeleted(t, env)
	remove()
	waitFor(t, "discovery to be complete again", func() bool {
		_, err := v.Discovery.ServerPreferredNamespacedResources()
		return err == nil
	})
	if err := v.Finish(ctx, writes(), env, env); err != nil {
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
	if err := v.Finish(ctx, writes(), env, env); !errors.Is(err, exclusion.ErrNotAbsent) {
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
	if err := v.Finish(ctx, writes(), env, env); !errors.Is(err, exclusion.ErrNotAbsent) || !strings.Contains(err.Error(), "configmaps/left") {
		t.Fatalf("a namespace with an object left counted as absent: %v", err)
	}
	notDeleted(t, env)
	if err := admin.Delete(ctx, left); err != nil {
		t.Fatal(err)
	}
	if err := v.Finish(ctx, writes(), env, env); err != nil {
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
	if err := v.Finish(ctx, writes(), env, env); !errors.Is(err, exclusion.ErrIncompleteListing) {
		t.Fatalf("the environment was finished without listing its configmaps: %v", err)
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
