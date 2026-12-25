// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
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

// Under the manager, the reconciler takes a release from its creation to its effects, each
// step from a fresh read, while an update that changes only the status queues nothing: a
// status write, the operator's own or another writer's, does not start another pass. A
// change of the release's labels does.
func TestAStatusOnlyUpdateQueuesNoPassOfTheRelease(t *testing.T) {
	r := newRelease(t, 1, 1, "snapshot-1")
	key := client.ObjectKeyFromObject(r)
	effects := &recorder{}
	withManager(t, r.Namespace, effects)
	ran := awaitEffects(t, effects, 0, "a new release under the manager")

	ctx := context.Background()
	held := read(t, key)
	patch := client.MergeFrom(held.DeepCopy())
	meta.SetStatusCondition(&held.Status.Conditions, metav1.Condition{
		Type: "example.test/Other", Status: metav1.ConditionTrue, Reason: "Other", ObservedGeneration: held.Generation,
	})
	if err := admin.Status().Patch(ctx, held, patch, client.FieldOwner("example-other-writer")); err != nil {
		t.Fatalf("another writer's condition: %v", err)
	}
	// The manager's watch delivers an update within milliseconds of the write; a pass it
	// queued would have run within this window.
	time.Sleep(3 * time.Second)
	if got := effects.count(); got != ran {
		t.Fatalf("the effects ran %d times after another writer's status write, want %d: a status-only update queued a pass", got, ran)
	}

	held = read(t, key)
	patch = client.MergeFrom(held.DeepCopy())
	held.Labels = map[string]string{"example.test/changed": "true"}
	if err := admin.Patch(ctx, held, patch); err != nil {
		t.Fatalf("label the release: %v", err)
	}
	awaitEffects(t, effects, ran, "a label change under the manager")
}
