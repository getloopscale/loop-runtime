// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// objectsManager is the stable manager of the operator's applies of a revision's objects.
const objectsManager = "loop-cell-operator-objects"

func generationOf(t *testing.T, ns, name string) (int64, *appsv1.Deployment) {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, dep); err != nil {
		t.Fatal(err)
	}
	return dep.Generation, dep
}

// The API server bumps a Deployment's generation when its spec or its annotations change, and
// the Deployment controller then observes it and copies the annotations onto the ReplicaSet:
// a certifying write that moved the generation would start the very change the health read
// after it waits out, and the next pass would certify again, for ever. The certifying writes
// move the resourceVersion and leave the generation alone.
func TestTheCertifyingWritesLeaveTheGenerationOfTheDeployment(t *testing.T) {
	ctx := context.Background()
	ns := environment(t, "fencegen")
	served(t, ns, "web", 2)
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(2), "maxReplicaCount": int64(2)})
	before, read := generationOf(t, ns, "web")
	if floor, err := chain(t, ns).CertifyFloor(ctx, ns, "web"); err != nil || floor != 2 {
		t.Fatalf("certify the floor: %d, %v", floor, err)
	}
	after, dep := generationOf(t, ns, "web")
	if after != before {
		t.Errorf("the floor's certifying write moved the generation from %d to %d", before, after)
	}
	if dep.ResourceVersion == read.ResourceVersion {
		t.Errorf("the floor's certifying write left the resourceVersion at %s: it fences nothing", read.ResourceVersion)
	}
	if got := dep.Labels[scalebounds.FloorFenceLabel]; got != scalebounds.FloorFenceValue(2, read.ResourceVersion) {
		t.Errorf("label %s = %q, want the floor and the resourceVersion read, %q", scalebounds.FloorFenceLabel, got, scalebounds.FloorFenceValue(2, read.ResourceVersion))
	}

	paused := environment(t, "fencegenpause")
	served(t, paused, "web", 0)
	p := chain(t, paused)
	if err := p.Pause(ctx, paused, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, paused, "web", metav1.ConditionTrue)
	before, read = generationOf(t, paused, "web")
	if err := p.CertifyPause(ctx, paused, "web"); err != nil {
		t.Fatalf("certify the pause: %v", err)
	}
	after, dep = generationOf(t, paused, "web")
	if after != before {
		t.Errorf("the pause's certifying write moved the generation from %d to %d", before, after)
	}
	if got := dep.Labels[scalebounds.PauseFenceLabel]; got != read.ResourceVersion {
		t.Errorf("label %s = %q, want the resourceVersion read, %s", scalebounds.PauseFenceLabel, got, read.ResourceVersion)
	}
}

// The fence's label is held by a manager of its own once the certification ends: the next
// apply of the revision's objects, under their stable manager, never declares it, and would
// release it (one more write, and one more certification) if that manager held it.
func TestTheFenceLabelOutlivesTheNextApplyOfTheObjects(t *testing.T) {
	ctx := context.Background()
	ns := environment(t, "fencekeep")
	served(t, ns, "web", 2)
	configure(t, ns, "web", map[string]any{"minReplicaCount": int64(2), "maxReplicaCount": int64(2)})
	w := writer(t, ns)
	apply := func(annotation string) {
		t.Helper()
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"namespace": ns, "name": "web", "annotations": map[string]any{"revision": annotation}},
			"spec": map[string]any{
				"selector": map[string]any{"matchLabels": map[string]any{"app": "web"}},
				"template": map[string]any{
					"metadata": map[string]any{"labels": map[string]any{"app": "web"}},
					"spec":     map[string]any{"containers": []any{map[string]any{"name": "app", "image": "app"}}},
				},
			},
		}}
		if _, err := w.Apply(ctx, obj, objectsManager); err != nil {
			t.Fatalf("apply the objects (%s): %v", annotation, err)
		}
	}
	apply("1")
	if _, err := chain(t, ns).CertifyFloor(ctx, ns, "web"); err != nil {
		t.Fatalf("certify the floor: %v", err)
	}
	_, dep := generationOf(t, ns, "web")
	fenced := dep.Labels[scalebounds.FloorFenceLabel]
	if fenced == "" {
		t.Fatalf("the certification left no label %s", scalebounds.FloorFenceLabel)
	}
	holder := ""
	for _, e := range dep.ManagedFields {
		if barrier.AttemptManager(e.Manager) {
			t.Errorf("the certification left entry %s of an attempt on the deployment", e.Manager)
		}
		if e.FieldsV1 != nil && strings.Contains(string(e.FieldsV1.Raw), `"f:`+scalebounds.FloorFenceLabel+`"`) {
			holder = e.Manager + " " + string(e.Operation)
		}
	}
	if holder != scalebounds.FenceManager+" Apply" {
		t.Errorf("label %s is held by %q, want %s Apply", scalebounds.FloorFenceLabel, holder, scalebounds.FenceManager)
	}

	apply("2")
	_, dep = generationOf(t, ns, "web")
	if dep.Annotations["revision"] != "2" {
		t.Fatalf("the second apply stored nothing: annotations %v", dep.Annotations)
	}
	if got := dep.Labels[scalebounds.FloorFenceLabel]; got != fenced {
		raw, _ := json.Marshal(dep.ManagedFields)
		t.Errorf("after the next apply of the objects, label %s = %q, want %q; managed fields %s", scalebounds.FloorFenceLabel, got, fenced, raw)
	}
}

// The floor's label carries the floor and the resourceVersion the write was conditional on in
// a value the API server accepts for every floor and resourceVersion it can hold.
func TestTheFloorFenceValueIsAValidLabelValue(t *testing.T) {
	for _, c := range []struct {
		floor   int32
		version string
	}{{1, "1"}, {2, "208405"}, {2147483647, "18446744073709551615"}} {
		v := scalebounds.FloorFenceValue(c.floor, c.version)
		if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
			t.Errorf("FloorFenceValue(%d, %s) = %q: %v", c.floor, c.version, v, errs)
		}
		if !strings.Contains(v, c.version) {
			t.Errorf("FloorFenceValue(%d, %s) = %q does not carry the resourceVersion", c.floor, c.version, v)
		}
	}
	if scalebounds.FloorFenceValue(2, "7") == scalebounds.FloorFenceValue(3, "7") {
		t.Error("two floors on the same read give the same value")
	}
}
