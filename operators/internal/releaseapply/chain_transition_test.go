// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// chainSnapshot is scaledSnapshotOf as the render of the permanent scale chain emits an app of
// replicas fixed replicas: the Deployment carries none, and its canonical ScaledObject holds
// them as both bounds. The workload's content leaves the replicas out, so it reuses the root
// of the revision before the chain.
func chainSnapshot(t *testing.T, namespace string, replicas int64) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(scaledSnapshotOf(t, namespace, scaleContent, replicas, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range snap.Objects {
		if o.Manifest["kind"] == "Deployment" {
			unstructured.RemoveNestedField(o.Manifest, "spec", "replicas")
		}
	}
	snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: "web-workload", Manifest: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject", "metadata": map[string]any{"name": "web-scaledobject", "namespace": namespace},
		"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "web"}, "minReplicaCount": replicas, "maxReplicaCount": replicas,
			"triggers": []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}}}},
	}})
	key := func(o celldelivery.SnapshotObject) string {
		name, _, _ := unstructured.NestedString(o.Manifest, "metadata", "name")
		return strings.Join([]string{o.Root, o.Manifest["apiVersion"].(string), o.Manifest["kind"].(string), name}, "\x00")
	}
	slices.SortFunc(snap.Objects, func(a, b celldelivery.SnapshotObject) int { return strings.Compare(key(a), key(b)) })
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("the fixture's snapshot: %v", err)
	}
	return b
}

// scaledObjectExists reports whether the workload's canonical ScaledObject is in the cell.
func (f *effectsFixture) scaledObjectExists(t *testing.T) bool {
	t.Helper()
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: f.release.Namespace, Name: scalebounds.ScaledObjectName(f.deployment(t).Name)}, so)
	if err != nil && client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	return err == nil
}

// The first revision of the permanent scale chain on an environment a revision before it
// runs: the Deployment holds the replicas the earlier revision's apply declared, alone, and no
// ScaledObject. The chain's revision reuses the root, declares no replicas and adds the
// ScaledObject: its pass keeps the Deployment's replicas, rather than drop a field its manager
// owned alone to the API server's default of one (which the scale guard refuses while no
// ScaledObject bounds the Deployment), and so do its confirmation and the passes after.
func TestTheFirstRevisionOfTheScaleChainKeepsTheReplicasOfTheOneBefore(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return scaledSnapshotOf(t, ns, scaleContent, 3, false) }})
	f.applier.Scale = &stubScale{guard: true}
	f.confirmFirst(t)
	if got := f.replicas(t); got != 3 {
		t.Fatalf("the revision before the chain runs %d replicas, want 3", got)
	}
	f.deliver(t, 2, chainSnapshot(t, f.release.Namespace, 3))
	f.pass(t, "the pass of the chain's revision")
	if rec := f.record(t); rec.Candidate != 2 || rec.Snapshots[2]["web-workload"] != workloadRoot {
		t.Fatalf("record candidate %d with snapshot %v, want revision 2 reusing %s", rec.Candidate, rec.Snapshots[2], workloadRoot)
	}
	if got := f.replicas(t); got != 3 {
		t.Fatalf("the pass of the chain's revision left %d replicas, want 3", got)
	}
	if !f.scaledObjectExists(t) {
		t.Fatal("the pass of the chain's revision wrote no ScaledObject")
	}
	if err := f.applier.Confirm(context.Background(), read(t, f.key()), 2); err != nil {
		t.Fatalf("confirm revision 2: %v", err)
	}
	f.pass(t, "the pass after the confirmation")
	if got := f.replicas(t); got != 3 {
		t.Fatalf("after the confirmation the Deployment runs %d replicas, want 3", got)
	}
}

// The restore of the revision before the chain, once the chain's candidate is given up, while
// the candidate's HPA holds the replicas: the restore ends, with no ScaledObject of the
// candidate left, and the Deployment keeps the HPA's replicas. Taking them back to the
// confirmed revision's count would conflict with the HPA's field, and the scale guard refuses
// it, while the candidate's ScaledObject bounds them and once no ScaledObject is there; the
// next revision, of the chain, scales them again.
func TestARestoreFromTheScaleChainToTheRevisionBeforeIt(t *testing.T) {
	f := effectsFor(t, faults{snapshot: func(ns string) []byte { return scaledSnapshotOf(t, ns, scaleContent, 1, false) }})
	f.applier.Scale = &stubScale{guard: true}
	f.confirmFirst(t)
	f.deliver(t, 2, chainSnapshot(t, f.release.Namespace, 3))
	f.pass(t, "the pass of the chain's revision")
	ctx := context.Background()
	dep := f.deployment(t)
	scale := &autoscalingv1.Scale{}
	if err := admin.SubResource("scale").Get(ctx, dep, scale); err != nil {
		t.Fatal(err)
	}
	scale.Spec.Replicas = 3
	if err := admin.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale), client.FieldOwner("kube-controller-manager")); err != nil {
		t.Fatal(err)
	}
	// The restore writes the confirmed revision's Deployment, then deletes the candidate's
	// ScaledObject in the foreground; once the garbage collector took it, the abandon ends.
	if err := f.applier.Abandon(ctx, read(t, f.key()), 2); !errors.Is(err, releaseapply.ErrDependentsLeaving) {
		t.Fatalf("the first abandon of the chain's revision = %v, want ErrDependentsLeaving", err)
	}
	f.collect(t, scaledObjects, "web-scaledobject")
	if err := f.applier.Abandon(ctx, read(t, f.key()), 2); err != nil {
		t.Fatalf("abandon the chain's revision once its ScaledObject is gone: %v", err)
	}
	if f.scaledObjectExists(t) {
		t.Fatal("the candidate's ScaledObject outlived its abandonment")
	}
	if got := f.replicas(t); got != 3 {
		t.Fatalf("after the restore the Deployment runs %d replicas, want the HPA's 3", got)
	}
}
