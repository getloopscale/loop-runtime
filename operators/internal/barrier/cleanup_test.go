// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// The operator creates a namespace only to delete it, and only one its environment's record
// names, drained, marked for cleanup and not released, with the cleanup label and never the
// environment's: no other name and no other state.
func TestOperatorCreatesOnlyANamespaceMarkedForCleanup(t *testing.T) {
	ctx := context.Background()
	op := operatorClient(t)
	// record opens an environment over namespaces that do not exist, and brings its record
	// to the state named.
	record := func(t *testing.T, closed, marked, released bool) (env, name string) {
		t.Helper()
		env = fmt.Sprintf("cleanup-%d", namespaceSeq.Add(1))
		name = env + "-a"
		if err := adminStore().Open(ctx, env, 1, name); err != nil {
			t.Fatal(err)
		}
		if closed {
			if err := adminStore().Close(ctx, env); err != nil {
				t.Fatal(err)
			}
		}
		if marked {
			if err := adminStore().MarkCleanup(ctx, env, name); err != nil {
				t.Fatal(err)
			}
		}
		if released {
			if err := adminStore().MarkReleased(ctx, env, name, "uid-1"); err != nil {
				t.Fatal(err)
			}
		}
		return env, name
	}
	// The operator sends the CREATE as an attempt, named in its field manager, as the proof does.
	create := func(env, name string, labels map[string]string) error {
		w := &barrier.Writer{Client: op, Record: adminStore(), Environment: env, Generation: 1}
		_, err := w.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}})
		return err
	}

	env, name := record(t, true, true, false)
	if err := create(env, name, map[string]string{barrier.CleanupLabel: env, barrier.EnvironmentLabel: env}); err == nil {
		t.Error("the operator created a namespace with the environment's label")
	}
	if err := create(env, name, map[string]string{}); err == nil {
		t.Error("the operator created a namespace without the cleanup label")
	}
	if err := create(env, env+"-other", map[string]string{barrier.CleanupLabel: env}); err == nil {
		t.Error("the operator created a namespace its environment's record does not name")
	}
	if err := op.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{barrier.CleanupLabel: env}}}); err == nil {
		t.Error("the operator created a namespace marked for cleanup without naming its attempt")
	}
	// A dry run is checked and leaves the record alone.
	dry, err := barrier.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{barrier.CleanupLabel: env}}},
		client.DryRunAll, client.FieldOwner(barrier.FieldManager(1, dry))); err != nil {
		t.Fatalf("the dry run of the namespace marked for cleanup: %v", err)
	}
	if err := op.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env + "-other", Labels: map[string]string{barrier.CleanupLabel: env}}},
		client.DryRunAll, client.FieldOwner(barrier.FieldManager(1, dry))); err == nil {
		t.Error("the dry run of a namespace the record does not name was admitted")
	}
	if r, err := adminStore().Get(ctx, env); err != nil || len(r.Pending) != 0 {
		t.Fatalf("a dry run went on record: %v, %v", err, r.PendingIDs())
	}
	if err := create(env, name, map[string]string{barrier.CleanupLabel: env}); err != nil {
		t.Fatalf("the operator could not create the namespace marked for cleanup: %v", err)
	}
	// Nothing is written in it, by anyone, and its labels stay as they were set.
	if err := admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: "written"}}); err == nil {
		t.Error("a ConfigMap was created in the namespace created again for cleanup")
	}
	if err := op.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: "written"}}); err == nil {
		t.Error("the operator created a ConfigMap in the namespace created again for cleanup")
	}
	for what, labels := range map[string]map[string]string{
		"without the cleanup label": {},
		"with the environment's":    {barrier.CleanupLabel: env, barrier.EnvironmentLabel: env},
		"with another environment":  {barrier.CleanupLabel: env + "-x"},
	} {
		ns := &corev1.Namespace{}
		if err := admin.Get(ctx, client.ObjectKey{Name: name}, ns); err != nil {
			t.Fatal(err)
		}
		ns.Labels = labels
		if err := admin.Update(ctx, ns); err == nil {
			t.Errorf("the namespace created again for cleanup was updated %s", what)
		}
	}
	if err := op.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatalf("the operator could not delete the namespace it created for cleanup: %v", err)
	}

	if err := adminStore().MarkCleanup(ctx, "", ""); err == nil {
		t.Error("a cleanup was put on the record of no environment")
	}
	openEnv, openName := record(t, false, false, false)
	if err := adminStore().MarkCleanup(ctx, openEnv, openName); err == nil {
		t.Error("a cleanup was put on the record of an open environment")
	}
	if err := create(openEnv, openName, map[string]string{barrier.CleanupLabel: openEnv}); err == nil {
		t.Error("the operator created a namespace of an open environment")
	}
	unmarkedEnv, unmarked := record(t, true, false, false)
	if err := create(unmarkedEnv, unmarked, map[string]string{barrier.CleanupLabel: unmarkedEnv}); err == nil {
		t.Error("the operator created a namespace not marked for cleanup")
	}
	releasedEnv, released := record(t, true, false, true)
	if err := create(releasedEnv, released, map[string]string{barrier.CleanupLabel: releasedEnv}); err == nil {
		t.Error("the operator created a released namespace not marked for cleanup")
	}

	// The operator deletes only a namespace marked for cleanup on a drained record.
	for what, closed := range map[string]bool{"not marked for cleanup": true, "of an open environment": false} {
		delEnv, delName := record(t, closed, false, false)
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: delName, Labels: map[string]string{barrier.CleanupLabel: delEnv}}}); err != nil {
			t.Fatal(err)
		}
		if err := op.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: delName}}); err == nil {
			t.Errorf("the operator deleted a namespace %s", what)
		}
		if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: delName}}); err != nil {
			t.Fatal(err)
		}
	}

	// Released, then marked for cleanup: a hold left under the gone name after the release.
	laterEnv, later := record(t, true, true, true)
	if err := create(laterEnv, later, map[string]string{barrier.CleanupLabel: laterEnv}); err != nil {
		t.Errorf("the operator could not create a released namespace marked for cleanup: %v", err)
	}

	// Once the environment is deleted, nothing is created for it any more.
	doneEnv, done := record(t, true, true, false)
	cm := &corev1.ConfigMap{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: platformNamespace, Name: barrier.Name(doneEnv)}, cm); err != nil {
		t.Fatal(err)
	}
	cm.Data["phase"] = string(barrier.PhaseDeleted)
	if err := admin.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := create(doneEnv, done, map[string]string{barrier.CleanupLabel: doneEnv}); err == nil {
		t.Error("the operator created a namespace of a deleted environment")
	}
	// Nor deleted: once the record is final, no CREATE of it can be in flight.
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: done, Labels: map[string]string{barrier.CleanupLabel: doneEnv}}}); err != nil {
		t.Fatal(err)
	}
	if err := op.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: done}}); err == nil {
		t.Error("the operator deleted a namespace of a deleted environment")
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: done}}); err != nil {
		t.Fatal(err)
	}

	live, err := newNamespace(ctx, "cleanup-live")
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: live}}); err == nil {
		t.Error("the operator deleted a namespace of an environment")
	}
}
