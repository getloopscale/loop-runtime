// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/apply"
)

func deployment(ns, name string, replicas int64) apply.Desired {
	d := worker(ns, name, name)
	if replicas > 0 {
		d.Object.Object["spec"].(map[string]any)["replicas"] = replicas
	} else {
		delete(d.Object.Object["spec"].(map[string]any), "replicas")
	}
	return d
}

func hpa(ns, name string, min, max int64) apply.Desired {
	return apply.Desired{Object: object(gvkHPA, ns, name, map[string]any{
		"scaleTargetRef": map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": name},
		"minReplicas":    min,
		"maxReplicas":    max,
		"metrics": []any{map[string]any{
			"type": "Resource",
			"resource": map[string]any{
				"name":   "cpu",
				"target": map[string]any{"type": "Utilization", "averageUtilization": int64(80)},
			},
		}},
	})}
}

// replicaWatch records every value spec.replicas of a Deployment takes.
type replicaWatch struct {
	mu     sync.Mutex
	values []int32
	stop   context.CancelFunc
	done   chan struct{}
}

func watchReplicas(t *testing.T, c client.Client, ns, name string) *replicaWatch {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := &replicaWatch{stop: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		for ctx.Err() == nil {
			d := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, d); err == nil && d.Spec.Replicas != nil {
				w.mu.Lock()
				if n := len(w.values); n == 0 || w.values[n-1] != *d.Spec.Replicas {
					w.values = append(w.values, *d.Spec.Replicas)
				}
				w.mu.Unlock()
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	t.Cleanup(w.Stop)
	return w
}

func (w *replicaWatch) Stop() {
	w.stop()
	<-w.done
}

func (w *replicaWatch) Values() []int32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]int32(nil), w.values...)
}

func waitReplicas(t *testing.T, c client.Client, ns, name string, want int32) {
	t.Helper()
	waitFor(t, 3*time.Minute, fmt.Sprintf("%s at %d replicas", name, want), func() (bool, error) {
		d := &appsv1.Deployment{}
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, d); err != nil {
			return false, err
		}
		return d.Spec.Replicas != nil && *d.Spec.Replicas == want, fmt.Errorf("spec.replicas %v", d.Spec.Replicas)
	})
}

// waitSettled waits until the Deployment controller has finished acting on a count: after
// that, nothing but a new write moves the resourceVersion.
func waitSettled(t *testing.T, c client.Client, ns, name string, want int32) {
	t.Helper()
	waitFor(t, 3*time.Minute, fmt.Sprintf("%s settled at %d replicas", name, want), func() (bool, error) {
		d := &appsv1.Deployment{}
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, d); err != nil {
			return false, err
		}
		settled := d.Spec.Replicas != nil && *d.Spec.Replicas == want &&
			d.Status.ObservedGeneration == d.Generation && d.Status.Replicas == want &&
			d.Status.ReadyReplicas == want && d.Status.UpdatedReplicas == want
		return settled, fmt.Errorf("spec %v, status %+v", d.Spec.Replicas, d.Status)
	})
}

// TestReplicaHandoffWhenHPANeverWrites: a workload at 3 replicas moves to an HPA whose range
// holds 3, so the HPA never writes. The count stays at 3 the whole time: it never falls to
// the default of one replica when the declarative configuration drops spec.replicas.
func TestReplicaHandoffWhenHPANeverWrites(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "scale-to-hpa")
	if err := e.applyAll(ctx, []apply.Desired{deployment(e.ns, "api", 3)}); err != nil {
		t.Fatal(err)
	}
	waitReplicas(t, e.raw, e.ns, "api", 3)
	w := watchReplicas(t, e.raw, e.ns, "api")

	e.restart(2, 0, false)
	h := &apply.ScaleHandoff{Applier: e.applier}
	if err := h.ToAutoscaler(ctx, deployment(e.ns, "api", 0), hpa(e.ns, "api", 2, 5)); err != nil {
		t.Fatal(err)
	}
	// Two HPA sync periods (15 s each by default) without a write.
	time.Sleep(35 * time.Second)
	w.Stop()
	if got := w.Values(); fmt.Sprint(got) != "[3]" {
		t.Errorf("spec.replicas took the values %v during the handoff, want only [3]", got)
	}
	live := get(t, e.raw, gvkDeployment, e.ns, "api")
	if !apply.HoldsApply(live, apply.ManagerScaleHandoff) {
		t.Errorf("%s holds no spec.replicas after the handoff", apply.ManagerScaleHandoff)
	}
	if !apply.HoldsApply(live, apply.ManagerDeclarative) {
		t.Errorf("%s lost the rest of the workload", apply.ManagerDeclarative)
	}
}

// TestManualScaleHandoffRetriesConcurrentScale: a workload an HPA holds at 4 replicas goes back
// to a manual count of 3. Between the read of /scale and the takeover, someone scales it to 5;
// the takeover is refused, starts again on 5, and the count goes 4, 5, 3: never back to the
// stale 4 and never to one replica. The Deployment is settled before each read, so the one
// restart is the concurrent scale and not a status write of the Deployment controller.
func TestManualScaleHandoffRetriesConcurrentScale(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "scale-to-manual")
	if err := e.applyAll(ctx, []apply.Desired{deployment(e.ns, "api", 0), hpa(e.ns, "api", 4, 4)}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e.raw, e.ns, "api", 4)
	w := watchReplicas(t, e.raw, e.ns, "api")
	waitFor(t, time.Minute, "the watch to see 4 replicas", func() (bool, error) {
		return fmt.Sprint(w.Values()) == "[4]", fmt.Errorf("%v", w.Values())
	})

	e.restart(2, 0, false)
	concurrent := false
	h := &apply.ScaleHandoff{
		Applier: e.applier,
		BeforeTakeover: func(ctx context.Context) error {
			if concurrent {
				return nil
			}
			concurrent = true
			target := &appsv1.Deployment{}
			if err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "api"}, target); err != nil {
				return err
			}
			scale := &autoscalingv1.Scale{}
			if err := e.raw.SubResource("scale").Get(ctx, target, scale); err != nil {
				return err
			}
			scale.Spec.Replicas = 5
			if err := e.raw.SubResource("scale").Update(ctx, target, client.WithSubResourceBody(scale),
				client.FieldOwner("concurrent-writer")); err != nil {
				return err
			}
			waitSettled(t, e.raw, e.ns, "api", 5)
			return nil
		},
	}
	hpaRef := apply.ObjectRef{GVK: gvkHPA, Namespace: e.ns, Name: "api"}
	if err := h.ToManual(ctx, deployment(e.ns, "api", 3), []apply.ObjectRef{hpaRef}); err != nil {
		t.Fatal(err)
	}
	waitReplicas(t, e.raw, e.ns, "api", 3)
	time.Sleep(time.Second)
	w.Stop()
	if h.Restarts != 1 {
		t.Errorf("the takeover started again %d times, want 1", h.Restarts)
	}
	if got := w.Values(); fmt.Sprint(got) != "[4 5 3]" {
		t.Errorf("spec.replicas took the values %v, want [4 5 3]", got)
	}
	if n, _, _ := unstructured.NestedInt64(get(t, e.raw, gvkDeployment, e.ns, "api").Object, "spec", "replicas"); n != 3 {
		t.Errorf("final count %d, want 3", n)
	}
}
