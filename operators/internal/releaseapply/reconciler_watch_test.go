// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// withManager runs the reconciler under a manager of the test's API server, as the cell
// operator registers it (SetupWithManager), until the test ends. Its cache holds namespace
// alone: the API server is shared with every other test and their releases.
func withManager(t *testing.T, namespace string, effects *recorder) {
	t.Helper()
	mgr, err := manager.New(adminConfig, manager.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
		Cache:                  cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := reconciler(t, admin, admin, effects).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(run) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("the manager: %v", err)
		}
	})
}

// awaitEffects waits until the effects ran more than n times, and returns how many times.
func awaitEffects(t *testing.T, effects *recorder, n int, what string) int {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for effects.count() <= n {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the effects ran %d times within a minute, want more than %d", what, effects.count(), n)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return effects.count()
}

// Under the manager, as the cell operator registers it, the reconciler takes a new release
// to its effects: the finalizer's update queues the next step, and each status write of the
// operator requeues the release itself, since the filter drops the update it causes.
func TestTheManagerTakesANewReleaseToItsEffects(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	effects := &recorder{}
	withManager(t, r.Namespace, effects)
	awaitEffects(t, effects, 0, "a new release under the manager")
	seen := effects.calls[0]
	if !slices.Contains(seen.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) || seen.Status.Intent == nil {
		t.Fatalf("the effects started on finalizers %v and intent %+v, want the finalizer and the intent", seen.Finalizers, seen.Status.Intent)
	}
}

// ReleaseChanged, on updates the API server made, drops those that change only the status (the
// operator's own write and another writer's condition) and lets through a change of the spec,
// the labels, the annotations, the finalizers, and the mark of deletion.
func TestReleaseChangedLetsThroughOnlyWhatIsNotTheStatus(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	ctx := context.Background()
	filter := releaseapply.ReleaseChanged()
	update := func(what string, want bool, change func(*loopruntimev1.EnvironmentRelease) error) {
		t.Helper()
		before := read(t, key)
		if err := change(before.DeepCopy()); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		after := read(t, key)
		if after.ResourceVersion == before.ResourceVersion {
			t.Fatalf("%s stored nothing: the case tests no update", what)
		}
		if got := filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}); got != want {
			t.Errorf("ReleaseChanged of the update by %s = %v, want %v", what, got, want)
		}
	}
	merge := func(c func(*loopruntimev1.EnvironmentRelease)) func(*loopruntimev1.EnvironmentRelease) error {
		return func(held *loopruntimev1.EnvironmentRelease) error {
			patch := client.MergeFrom(held.DeepCopy())
			c(held)
			return admin.Patch(ctx, held, patch)
		}
	}
	update("the finalizer", true, merge(func(h *loopruntimev1.EnvironmentRelease) {
		h.Finalizers = append(h.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer)
	}))
	update("the operator's status write", false, func(h *loopruntimev1.EnvironmentRelease) error {
		return releaseapply.RecordStatus(ctx, admin, h, releaseapply.Admit(h).Status)
	})
	update("another writer's condition", false, func(h *loopruntimev1.EnvironmentRelease) error {
		patch := client.MergeFrom(h.DeepCopy())
		meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{
			Type: "example.test/Other", Status: metav1.ConditionTrue, Reason: "Other", ObservedGeneration: h.Generation,
		})
		return admin.Status().Patch(ctx, h, patch, client.FieldOwner("example-other-writer"))
	})
	update("a label", true, merge(func(h *loopruntimev1.EnvironmentRelease) { h.Labels = map[string]string{"example.test/l": "1"} }))
	update("an annotation", true, merge(func(h *loopruntimev1.EnvironmentRelease) { h.Annotations = map[string]string{"example.test/a": "1"} }))
	update("a new revision", true, merge(func(h *loopruntimev1.EnvironmentRelease) {
		h.Spec.Revision, h.Spec.Snapshot = 2, []byte("snapshot-2")
	}))
	update("the deletion", true, func(h *loopruntimev1.EnvironmentRelease) error { return admin.Delete(ctx, h) })
}
