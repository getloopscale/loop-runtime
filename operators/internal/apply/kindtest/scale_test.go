// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/getloopscale/loop-runtime/operators/internal/apply"
)

func deployment(ns, name string, replicas int64) apply.Desired {
	d := worker(ns, name, name)
	if replicas > 0 {
		d.Object.Object["spec"].(map[string]any)["replicas"] = replicas
		d.Modalities = manual
	} else {
		delete(d.Object.Object["spec"].(map[string]any), "replicas")
		d.Modalities = autoscale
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

// kedaScaler scales a Deployment between min and max with a cron trigger that asks for want.
func kedaScaler(ns, name string, min, max int64, want int) apply.Desired {
	return apply.Desired{Object: object(gvkScaledObject, ns, name, map[string]any{
		"scaleTargetRef":  map[string]any{"name": name},
		"minReplicaCount": min,
		"maxReplicaCount": max,
		"pollingInterval": int64(5),
		"triggers":        []any{cronWindow(want)},
	})}
}

// watchClient has no client timeout: the harness's 20 s timeout would end a watch in the
// middle of an operation.
func watchClient(t *testing.T) client.WithWatch {
	t.Helper()
	cfg := rest.CopyConfig(restConfig)
	cfg.Timeout = 0
	wc, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return wc
}

// sample is one state of spec.replicas a watch saw, with the managers that owned it.
type sample struct {
	replicas int32
	owners   string
}

// replicaWatch follows a Deployment through a watch that starts at the resourceVersion read
// before the operation, so it sees every version the API server stored, in order.
type replicaWatch struct {
	mu      sync.Mutex
	samples []sample
	stop    context.CancelFunc
	done    chan struct{}
	err     error
}

func replicaOwners(d *appsv1.Deployment) string {
	want := fieldpath.MakePathOrDie("spec", "replicas")
	var out []string
	for _, e := range d.ManagedFields {
		set := &fieldpath.Set{}
		if e.FieldsV1 == nil || set.FromJSON(strings.NewReader(string(e.FieldsV1.Raw))) != nil {
			continue
		}
		if set.Has(want) {
			out = append(out, e.Manager+"/"+string(e.Operation))
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

func watchReplicas(t *testing.T, ns, name string) *replicaWatch {
	t.Helper()
	wc := watchClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	start := &appsv1.Deployment{}
	if err := wc.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, start); err != nil {
		t.Fatal(err)
	}
	w := &replicaWatch{stop: cancel, done: make(chan struct{})}
	w.record(start)
	stream, err := wc.Watch(ctx, &appsv1.DeploymentList{}, client.InNamespace(ns),
		client.MatchingFields{"metadata.name": name}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: start.ResourceVersion}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(w.done)
		defer stream.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-stream.ResultChan():
				if !ok {
					w.mu.Lock()
					if ctx.Err() == nil {
						w.err = fmt.Errorf("the watch closed before the test ended")
					}
					w.mu.Unlock()
					return
				}
				if ev.Type == watch.Error {
					w.mu.Lock()
					if ctx.Err() == nil { // Stop cancels the stream, which ends in an error event
						w.err = fmt.Errorf("watch error: %v", ev.Object)
					}
					w.mu.Unlock()
					return
				}
				if d, ok := ev.Object.(*appsv1.Deployment); ok {
					w.record(d)
				}
			}
		}
	}()
	t.Cleanup(w.Stop)
	return w
}

func (w *replicaWatch) record(d *appsv1.Deployment) {
	if d.Spec.Replicas == nil {
		return
	}
	s := sample{replicas: *d.Spec.Replicas, owners: replicaOwners(d)}
	w.mu.Lock()
	defer w.mu.Unlock()
	if n := len(w.samples); n == 0 || w.samples[n-1] != s {
		w.samples = append(w.samples, s)
	}
}

func (w *replicaWatch) Stop() {
	w.stop()
	<-w.done
}

// Values returns the successive counts and the successive owner sets, each without repeats.
func (w *replicaWatch) Values(t *testing.T) (counts []int32, owners []string) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		t.Fatal(w.err)
	}
	for _, s := range w.samples {
		if len(counts) == 0 || counts[len(counts)-1] != s.replicas {
			counts = append(counts, s.replicas)
		}
		if len(owners) == 0 || owners[len(owners)-1] != s.owners {
			owners = append(owners, s.owners)
		}
	}
	return counts, owners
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

// waitHPASynced waits until the HPA controller has evaluated the HPA after the handoff: it
// read the workload's /scale at want replicas (AbleToScale) and recorded it. That is the
// evidence it had its chance to write, instead of a sleep. The cell has no metrics server, so
// the HPA computes no desired count and never scales on its own.
func waitHPASynced(t *testing.T, c client.Client, ns, name string, want int64) {
	t.Helper()
	waitFor(t, 2*time.Minute, "the HPA "+name+" to sync", func() (bool, error) {
		h := get(t, c, gvkHPA, ns, name)
		current, _, _ := unstructured.NestedInt64(h.Object, "status", "currentReplicas")
		conds, _, _ := unstructured.NestedSlice(h.Object, "status", "conditions")
		return current == want && conditionTrue(h, "AbleToScale"), fmt.Errorf("current %d, conditions %v", current, conds)
	})
}

// TestReplicaHandoffWhenHPANeverWrites: a workload at 3 replicas moves to an HPA whose range
// holds 3, so the HPA never writes. A watch from the version read before the handoff sees
// every stored version: the count is 3 in all of them, and spec.replicas passes from the
// operator, to the operator and the handoff manager together, to the handoff manager alone,
// never to nobody.
func TestReplicaHandoffWhenHPANeverWrites(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "scale-to-hpa")
	if err := e.applyAll(ctx, []apply.Desired{deployment(e.ns, "api", 3)}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e.raw, e.ns, "api", 3)
	w := watchReplicas(t, e.ns, "api")

	e.restart(2, 0, false)
	h := &apply.ScaleHandoff{Applier: e.applier}
	if err := h.ToAutoscaler(ctx, deployment(e.ns, "api", 0), hpa(e.ns, "api", 3, 3)); err != nil {
		t.Fatal(err)
	}
	waitHPASynced(t, e.raw, e.ns, "api", 3)
	w.Stop()
	counts, owners := w.Values(t)
	if fmt.Sprint(counts) != "[3]" {
		t.Errorf("spec.replicas took the values %v during the handoff, want only [3]", counts)
	}
	// The watch shows values and owners, not requests: the audit log shows the HPA
	// controller never wrote the Deployment, through /scale or otherwise.
	if writes := auditedWrites(t, e.ns, "deployments", "api", "horizontal-pod-autoscaler"); len(writes) != 0 {
		t.Errorf("the HPA controller wrote the Deployment: %v", writes)
	}
	op, hand := apply.ManagerDeclarative+"/Apply", apply.ManagerScaleHandoff+"/Apply"
	both := strings.Join([]string{op, hand}, ",")
	if both > strings.Join([]string{hand, op}, ",") {
		both = strings.Join([]string{hand, op}, ",")
	}
	if want := []string{op, both, hand}; fmt.Sprint(owners) != fmt.Sprint(want) {
		t.Errorf("owners of spec.replicas went %q, want %q", owners, want)
	}
}

// TestHPAWritesAreSeenInTheAuditLog proves auditedWrites can see an HPA controller write,
// so its empty answer above means something: an HPA whose minimum is above the count scales
// the workload through /scale.
func TestHPAWritesAreSeenInTheAuditLog(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "scale-audit-sees")
	if err := e.applyAll(ctx, []apply.Desired{deployment(e.ns, "api", 0), hpa(e.ns, "api", 2, 2)}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e.raw, e.ns, "api", 2)
	if writes := auditedWrites(t, e.ns, "deployments", "api", "horizontal-pod-autoscaler"); len(writes) == 0 {
		t.Error("the audit log shows no write of the HPA controller, which scaled the Deployment from 1 to 2")
	} else {
		t.Logf("the HPA controller's writes: %v", writes)
	}
}

// TestManualScaleHandoffRetriesConcurrentScale: a workload an HPA holds at 4 replicas goes back
// to a manual count of 3. Between the read of /scale and the hold, someone scales it to 5;
// the hold is refused and starts again on 5. The watch sees 4, 5, 3: never back to the stale
// 4 and never one replica, and the operator ends as the only owner of spec.replicas.
func TestManualScaleHandoffRetriesConcurrentScale(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "scale-to-manual")
	if err := e.applyAll(ctx, []apply.Desired{deployment(e.ns, "api", 0), hpa(e.ns, "api", 4, 4)}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e.raw, e.ns, "api", 4)
	hpaUID := get(t, e.raw, gvkHPA, e.ns, "api").GetUID()
	w := watchReplicas(t, e.ns, "api")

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
			return e.raw.SubResource("scale").Update(ctx, target, client.WithSubResourceBody(scale),
				client.FieldOwner("concurrent-writer"))
		},
	}
	hpaRef := apply.ObjectRef{GVK: gvkHPA, Namespace: e.ns, Name: "api", UID: hpaUID}
	if err := h.ToManual(ctx, deployment(e.ns, "api", 3), []apply.ObjectRef{hpaRef}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e.raw, e.ns, "api", 3)
	w.Stop()
	if h.Restarts < 1 {
		t.Errorf("the hold started again %d times, want at least 1 (the concurrent scale)", h.Restarts)
	}
	counts, owners := w.Values(t)
	if fmt.Sprint(counts) != "[4 5 3]" {
		t.Errorf("spec.replicas took the values %v, want [4 5 3]", counts)
	}
	if last := owners[len(owners)-1]; last != apply.ManagerDeclarative+"/Apply" {
		t.Errorf("spec.replicas ends owned by %q, want only %s (history %q)", last, apply.ManagerDeclarative, owners)
	}
	// The first state is the autoscaler's, from before the handoff: a write through /scale
	// may leave spec.replicas with no applied owner. From the hold on, it always has one.
	for _, o := range owners[1:] {
		if o == "" {
			t.Errorf("spec.replicas had no owner at some version during the handoff (history %q)", owners)
		}
	}
}

// hpaWatch records the set of HPAs of a namespace after every change, from a watch.
type hpaWatch struct {
	mu   sync.Mutex
	sets []string
	live map[string]bool
	err  error
	stop context.CancelFunc
	done chan struct{}
}

func watchHPAs(t *testing.T, ns string) *hpaWatch {
	t.Helper()
	wc := watchClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvkHPA.GroupVersion().WithKind("HorizontalPodAutoscalerList"))
	if err := wc.List(ctx, list, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	h := &hpaWatch{live: map[string]bool{}, stop: cancel, done: make(chan struct{})}
	for _, item := range list.Items {
		h.live[item.GetName()] = true
	}
	h.snapshot()
	stream, err := wc.Watch(ctx, list, client.InNamespace(ns), &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: list.GetResourceVersion()}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(h.done)
		defer stream.Stop()
		for ev := range stream.ResultChan() {
			if ev.Type == watch.Error {
				h.mu.Lock()
				if ctx.Err() == nil { // Stop cancels the stream, which ends in an error event
					h.err = fmt.Errorf("watch error: %v", ev.Object)
				}
				h.mu.Unlock()
				return
			}
			u, ok := ev.Object.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			h.mu.Lock()
			if ev.Type == watch.Deleted {
				delete(h.live, u.GetName())
			} else {
				h.live[u.GetName()] = true
			}
			h.mu.Unlock()
			h.snapshot()
		}
		h.mu.Lock()
		if ctx.Err() == nil {
			h.err = fmt.Errorf("the HPA watch closed before the test ended")
		}
		h.mu.Unlock()
	}()
	t.Cleanup(h.Stop)
	return h
}

func (h *hpaWatch) snapshot() {
	h.mu.Lock()
	defer h.mu.Unlock()
	var names []string
	for n := range h.live {
		names = append(names, n)
	}
	slices.Sort(names)
	s := strings.Join(names, ",")
	if len(h.sets) == 0 || h.sets[len(h.sets)-1] != s {
		h.sets = append(h.sets, s)
	}
}

func (h *hpaWatch) Stop() {
	h.stop()
	<-h.done
}

func (h *hpaWatch) Sets(t *testing.T) []string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		t.Fatal(h.err)
	}
	return append([]string(nil), h.sets...)
}

// TestAutoscalerSwitchHPAToKEDAAndBack: a workload an HPA scales at 3 moves to a KEDA
// ScaledObject at 3, then back to an HPA. The count is held at its current value while the
// old autoscaler is retired and confirmed gone, and only then is the new one applied: the
// watches see 3 replicas throughout and never two HPAs (the plain one and the one KEDA
// derives) at once.
func TestAutoscalerSwitchHPAToKEDAAndBack(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "scale-switch")
	if err := e.applyAll(ctx, []apply.Desired{deployment(e.ns, "api", 0), hpa(e.ns, "api", 3, 3)}); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e.raw, e.ns, "api", 3)
	replicas := watchReplicas(t, e.ns, "api")
	hpas := watchHPAs(t, e.ns)

	e.restart(2, 0, false)
	h := &apply.ScaleHandoff{Applier: e.applier}
	plain := apply.ObjectRef{GVK: gvkHPA, Namespace: e.ns, Name: "api", UID: get(t, e.raw, gvkHPA, e.ns, "api").GetUID()}
	if err := h.SwitchAutoscaler(ctx, deployment(e.ns, "api", 0), []apply.ObjectRef{plain}, kedaScaler(e.ns, "api", 3, 3, 3)); err != nil {
		t.Fatalf("HPA to KEDA: %v", err)
	}
	waitFor(t, 2*time.Minute, "KEDA to derive its HPA", func() (bool, error) {
		so := get(t, e.raw, gvkScaledObject, e.ns, "api")
		name, _, _ := unstructured.NestedString(so.Object, "status", "hpaName")
		return name == "keda-hpa-api" && conditionTrue(so, "Ready"), fmt.Errorf("hpaName %q", name)
	})
	waitHPASynced(t, e.raw, e.ns, "keda-hpa-api", 3)

	e.restart(3, 0, false)
	h = &apply.ScaleHandoff{Applier: e.applier}
	keda := apply.ObjectRef{GVK: gvkScaledObject, Namespace: e.ns, Name: "api", UID: get(t, e.raw, gvkScaledObject, e.ns, "api").GetUID()}
	if err := h.SwitchAutoscaler(ctx, deployment(e.ns, "api", 0), []apply.ObjectRef{keda}, hpa(e.ns, "api", 3, 3)); err != nil {
		t.Fatalf("KEDA to HPA: %v", err)
	}
	waitHPASynced(t, e.raw, e.ns, "api", 3)
	replicas.Stop()
	hpas.Stop()

	counts, owners := replicas.Values(t)
	if fmt.Sprint(counts) != "[3]" {
		t.Errorf("spec.replicas took the values %v through both switches, want only [3]", counts)
	}
	sets := hpas.Sets(t)
	for _, s := range sets {
		if strings.Contains(s, ",") {
			t.Errorf("two HPAs at once: %s (history %q)", s, sets)
		}
	}
	if want := []string{"api", "", "keda-hpa-api", "", "api"}; fmt.Sprint(sets) != fmt.Sprint(want) {
		t.Errorf("HPAs went %q, want %q", sets, want)
	}
	// The first state is the autoscaler's, from before the handoff: a write through /scale
	// may leave spec.replicas with no applied owner. From the hold on, it always has one.
	for _, o := range owners[1:] {
		if o == "" {
			t.Errorf("spec.replicas had no owner at some version during the handoff (history %q)", owners)
		}
	}
	t.Logf("owners of spec.replicas: %q; HPAs: %q", owners, sets)
}

// transfer is one of the three handoffs of spec.replicas. prepare reads what it retires
// before the first attempt, and returns the transfer a fresh process runs.
type transfer struct {
	name    string
	prepare func() func(h *apply.ScaleHandoff) error
}

// TestHandoffsResumeAfterACrashAfterEachWrite: a workload goes from a manual count of 3 to an
// HPA, from the HPA to a KEDA ScaledObject, and back to manual, all holding 3. For each of the
// three transfers and each of its writes (the journal's included), the process dies right
// after the write landed, with the answer lost, and a new process runs the same transfer
// again: it must finish it. Watches from the start see 3 replicas at every version, spec.replicas
// always owned, and never two HPAs at once (codex review of #1074).
//
// The runs are deterministic, so every point is required: while a transfer runs, a webhook
// refuses every write of KEDA and the HPA controller to the autoscalers (but the removal of a
// finalizer), and the only conflicts are injected, conflicts times, by changing the Deployment
// right before the handoff writes it. Each point is a write named by what it writes, its
// attempt and the API server's answer, and the crash run must hit the same one. The test runs
// with 0 and with 4 injected conflicts. TestAutoscalerSwitchHPAToKEDAAndBack keeps KEDA free.
func TestHandoffsResumeAfterACrashAfterEachWrite(t *testing.T) {
	for _, conflicts := range []int{0, 4} {
		t.Run(fmt.Sprintf("%d injected conflicts", conflicts), func(t *testing.T) {
			handoffsResumeAfterACrash(t, conflicts)
		})
	}
}

func handoffsResumeAfterACrash(t *testing.T, conflicts int) {
	ctx := context.Background()
	// A crash between the Begin of an autoscaler CREATE and its send leaves that CREATE open
	// for good: nothing proves it was never sent, and the next handoff refuses to start
	// (ErrWriterPending). The test checks that refusal and goes on in a new cell.
	var (
		e        *env
		barrier  *writerBarrier
		replicas *replicaWatch
		hpas     *hpaWatch
		cells    int
	)
	unsent := map[string]bool{}
	fresh := func() {
		cells++
		e = newEnv(t, fmt.Sprintf("scale-resume-%d-%d", conflicts, cells))
		if err := e.applyAll(ctx, []apply.Desired{deployment(e.ns, "api", 3)}); err != nil {
			t.Fatal(err)
		}
		waitSettled(t, e.raw, e.ns, "api", 3)
		barrier = startWriterBarrier(t, e.ns)
		replicas = watchReplicas(t, e.ns, "api")
		hpas = watchHPAs(t, e.ns)
	}
	// retire checks what a cell saw over its life: 3 replicas at every version,
	// spec.replicas always owned, never two HPAs.
	retire := func() {
		replicas.Stop()
		hpas.Stop()
		counts, owners := replicas.Values(t)
		if fmt.Sprint(counts) != "[3]" {
			t.Errorf("%s: spec.replicas took the values %v, want only [3]", e.ns, counts)
		}
		for _, o := range owners {
			if o == "" {
				t.Errorf("%s: spec.replicas had no owner at some version (history %q)", e.ns, owners)
			}
		}
		for _, set := range hpas.Sets(t) {
			if strings.Contains(set, ",") {
				t.Errorf("%s: two HPAs at once: %s", e.ns, set)
			}
		}
	}
	fresh()
	uid := func(gvk schema.GroupVersionKind, name string) apply.ObjectRef {
		return apply.ObjectRef{GVK: gvk, Namespace: e.ns, Name: name, UID: get(t, e.raw, gvk, e.ns, name).GetUID()}
	}
	bumps := 0
	bump := func() error {
		bumps++
		d := object(gvkDeployment, e.ns, "api", nil)
		patch := fmt.Sprintf(`{"metadata":{"annotations":{"test.loopscale.dev/conflict":"%d"}}}`, bumps)
		return e.raw.Patch(ctx, d, client.RawPatch(types.MergePatchType, []byte(patch)), client.FieldOwner("conflict-injector"))
	}
	// The conflicts go to the switch from the HPA to KEDA, the transfer KEDA raced with.
	const conflicted = "HPA to KEDA"
	transfers := []transfer{
		{"manual to HPA", func() func(h *apply.ScaleHandoff) error {
			return func(h *apply.ScaleHandoff) error {
				return h.ToAutoscaler(ctx, deployment(e.ns, "api", 0), hpa(e.ns, "api", 3, 3))
			}
		}},
		{conflicted, func() func(h *apply.ScaleHandoff) error {
			from := []apply.ObjectRef{uid(gvkHPA, "api")}
			return func(h *apply.ScaleHandoff) error {
				return h.SwitchAutoscaler(ctx, deployment(e.ns, "api", 0), from, kedaScaler(e.ns, "api", 3, 3, 3))
			}
		}},
		{"KEDA to manual", func() func(h *apply.ScaleHandoff) error {
			from := []apply.ObjectRef{uid(gvkScaledObject, "api")}
			return func(h *apply.ScaleHandoff) error {
				return h.ToManual(ctx, deployment(e.ns, "api", 3), from)
			}
		}},
	}
	// cycle runs the three transfers; the one at index crash dies at the write named p. It
	// returns the writes of each transfer, the steps each started again, the write the
	// crash hit, with its answer, and whether an autoscaler CREATE left open blocked the
	// cell.
	cycle := func(crash int, p writePoint) ([][]writePoint, []int, writePoint, bool) {
		var writes [][]writePoint
		var restarts []int
		var hit writePoint
		pendingCreate := ""
		for i, tf := range transfers {
			if pendingCreate != "" {
				run := tf.prepare()
				e.restart(2, 0, false)
				err := run(&apply.ScaleHandoff{Applier: e.applier})
				var sent []string
				for _, w := range e.writer.Points() {
					if !strings.HasPrefix(w.name, "journal") {
						sent = append(sent, w.name)
					}
				}
				if !errors.Is(err, apply.ErrWriterPending) || len(sent) != 0 {
					t.Fatalf("%s after %s was left open: err = %v, writes %v; want ErrWriterPending before any write", tf.name, pendingCreate, err, sent)
				}
				return writes, restarts, hit, true
			}
			run := tf.prepare()
			if i == crash {
				e.restartOn(2, p, true)
			} else {
				e.restart(2, 0, false)
			}
			if tf.name == conflicted && conflicts > 0 {
				e.writer.conflictOn, e.writer.conflicts, e.writer.bump = "apply Deployment/api", conflicts, bump
			}
			barrier.closed.Store(true)
			h := &apply.ScaleHandoff{Applier: e.applier}
			err := run(h)
			writes = append(writes, e.writer.Points())
			restarts = append(restarts, h.Restarts)
			// A run the fault stopped may end before the writes the conflicts go to.
			if injected, _ := e.writer.Injected(); injected == "" && e.writer.ConflictsLeft() != 0 {
				t.Fatalf("%s: %d of %d programmed conflicts were never injected", tf.name, e.writer.ConflictsLeft(), conflicts)
			}
			label := tf.name
			if i == crash {
				label = fmt.Sprintf("%s, crash at %s", tf.name, p)
			}
			injected, sent := e.writer.Injected()
			switch {
			case i == crash && injected != "":
				hit = writePoint{name: injected, occurrence: p.occurrence, outcome: e.writer.InjectedOutcome()}
				if !errors.Is(err, errCrash) {
					t.Fatalf("%s: err = %v, want the injected crash", label, err)
				}
				e.restart(2, 0, false)
				if err := run(&apply.ScaleHandoff{Applier: e.applier}); err != nil {
					t.Fatalf("%s: the next process did not finish the transfer: %v", label, err)
				}
				for _, o := range e.drain(t) {
					if unsent[o.ID] {
						continue
					}
					if !neverSent(o, injected, sent) {
						t.Fatalf("%s: operation left open: %s", label, o)
					}
					unsent[o.ID] = true
					if o.Kind == apply.OpCreate && (o.Ref.GVK.Kind == gvkHPA.Kind || o.Ref.GVK.Kind == gvkScaledObject.Kind) {
						pendingCreate = o.String()
					}
				}
			case err != nil:
				t.Fatalf("%s: %v", label, err)
			}
			barrier.closed.Store(false)
			if tf.name == conflicted {
				waitFor(t, 2*time.Minute, "KEDA to derive its HPA", func() (bool, error) {
					so := get(t, e.raw, gvkScaledObject, e.ns, "api")
					return conditionTrue(so, "Ready"), nil
				})
			}
		}
		waitSettled(t, e.raw, e.ns, "api", 3)
		return writes, restarts, hit, false
	}
	clean, cleanRestarts, _, _ := cycle(-1, writePoint{})
	t.Logf("writes of a clean cycle, per transfer: %v", clean)
	for i, tf := range transfers {
		want := 0
		if tf.name == conflicted {
			want = conflicts
		}
		if cleanRestarts[i] != want {
			t.Errorf("%s: %d steps started again after a refused precondition, want exactly the %d injected", tf.name, cleanRestarts[i], want)
		}
	}
	points, reached := 0, 0
	for i := range transfers {
		for _, p := range clean[i] {
			points++
			_, _, hit, blocked := cycle(i, p)
			if blocked {
				t.Logf("%s, crash at %s: the next handoff refused to start; a new cell goes on", transfers[i].name, p)
				retire()
				fresh()
			}
			if hit != p {
				t.Errorf("%s: the crash meant for %s hit %+v", transfers[i].name, p, hit)
				continue
			}
			reached++
		}
	}
	t.Logf("crash points reached: %d of %d; cells: %d", reached, points, cells)
	retire()
	t.Logf("operations never sent, left open: %d", len(unsent))
}
