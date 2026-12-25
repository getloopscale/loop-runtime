// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

var analysisRuns = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "analysisruns"}

// analysisRun is an AnalysisRun of one metric the Argo controller runs and that creates no
// object: a web probe of an address that answers nothing.
func analysisRun(ns, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "AnalysisRun",
		"metadata":   map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{
			"metrics": []any{map[string]any{
				"name":     "probe",
				"count":    int64(1),
				"provider": map[string]any{"web": map[string]any{"url": "http://127.0.0.1:1/"}},
			}},
		},
	}}
	return u
}

// within fails the test when done does not close in d.
func within(t *testing.T, what string, d time.Duration, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not happen within %s", what, d)
	}
}

// The cell's Argo controller runs an AnalysisRun created in any namespace: its status moves.
// Without it the deletion test below would pass on a cell that never runs one.
func TestArgoControllerRunsAnalysisRuns(t *testing.T) {
	ctx := context.Background()
	ns, err := namespace(ctx, "argo-runs", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adminDyn.Resource(analysisRuns).Namespace(ns).Create(ctx, analysisRun(ns, "probe"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		run, err := adminDyn.Resource(analysisRuns).Namespace(ns).Get(ctx, "probe", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if phase, _, _ := unstructured.NestedString(run.Object, "status", "phase"); phase != "" {
			t.Logf("the Argo controller set the phase %s", phase)
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the Argo controller did not run the AnalysisRun within two minutes")
		}
		time.Sleep(time.Second)
	}
}

// refusedByBarrier fails unless err is the barrier webhook's refusal.
func refusedByBarrier(t *testing.T, what string, err error) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("%s was not refused by the barrier", what)
	case !refusal(err):
		t.Errorf("%s failed, but not by the barrier's refusal: %v", what, err)
	}
}

// refusal tells whether the barrier's webhook refused a write.
func refusal(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), barrier.WebhookName)
}

// Every write of the operator outside the platform namespace reaches the barrier: an
// AnalysisRun as much as a ConfigMap, and in a namespace without the environment label too,
// such as one recreated under the name of a deleted environment's. A write without an
// attempt, or in a namespace of no environment, is refused. The operator's writes in the
// platform namespace, where its records live, do not go through it.
func TestEveryOperatorWriteReachesTheBarrier(t *testing.T) {
	ctx := context.Background()
	env := "reach-" + runID
	ns, err := namespace(ctx, "reach", env)
	if err != nil {
		t.Fatal(err)
	}
	// The record is the operator's own write in the platform namespace.
	switch err := writes().Open(ctx, env, 1, ns); {
	case refusal(err):
		t.Fatalf("the barrier refused the operator's write in the platform namespace, its record: %v", err)
	case err != nil:
		t.Fatal(err)
	}
	unlabeled, err := namespace(ctx, "reach-unlabeled", "")
	if err != nil {
		t.Fatal(err)
	}
	op := operatorClient(t)
	refusedByBarrier(t, "an AnalysisRun without an attempt", op.Create(ctx, analysisRun(ns, "no-attempt")))
	w := &barrier.Writer{Client: op, Dynamic: dyn, Record: writes(), Environment: env, Generation: 1, Audit: auditLog}
	_, err = w.Create(ctx, analysisRun(unlabeled, "unlabeled"))
	refusedByBarrier(t, "an AnalysisRun in a namespace without the environment label", err)
	platform := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: platformNamespace, Name: "reach-" + runID}}
	switch err := op.Create(ctx, platform); {
	case refusal(err):
		t.Errorf("the barrier refused the operator's write in the platform namespace: %v", err)
	case err != nil:
		t.Errorf("the operator's write in the platform namespace failed: %v", err)
	}
}

// The operator holds the environment's namespaces, creates the AnalysisRun of a canary step in
// the execution namespace, and the CREATE is held after admission while the environment
// closes and its namespaces are deleted. Without the holds the namespace controller finalizes
// the empty namespaces while the CREATE is held, and the AnalysisRun is then stored in a
// namespace already gone (the 404 that proves nothing). With them the namespaces stay
// terminating; the CREATE is on the barrier's record, so the environment is not deleted while
// it is held; released, the AnalysisRun is stored in the terminating namespace, which the
// namespace controller empties. The environment ends once the operator released the holds
// after the drain, and no AnalysisRun outlives it (GAnalysisBarrier, #1180).
func TestAnalysisRunNeverOutlivesDeletion(t *testing.T) {
	ctx := context.Background()
	env := "analysis-" + runID
	app, err := unheldNamespace(ctx, "analysis-app", env)
	if err != nil {
		t.Fatal(err)
	}
	exec, err := unheldNamespace(ctx, "analysis-exec", env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, env, 1, app, exec); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: env, Generation: 1, Audit: auditLog}
	for _, ns := range []string{app, exec} {
		if err := w.Hold(ctx, ns, operatorSubject()[0]); err != nil {
			t.Fatalf("the operator holds %s: %v", ns, err)
		}
	}

	held, release := holds.arm("")
	t.Cleanup(release)
	created := make(chan struct{})
	var createErr error
	go func() {
		defer close(created)
		_, createErr = w.Create(ctx, analysisRun(exec, "step-1"))
	}()
	within(t, "the CREATE of the AnalysisRun reaching the hold point", time.Minute, held)
	heldAt := time.Now()

	// The webhooks run in parallel: the barrier answers while the hold point holds.
	attempt, err := pendingFor(ctx, env, exec, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	if err := writes().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{app, exec} {
		if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	deleted := time.Now()
	if err := verifier().Finish(ctx, writes(), env); !errors.Is(err, barrier.ErrNotDrained) {
		t.Fatalf("the environment ended with the AnalysisRun CREATE held: %v", err)
	}
	// The namespace controller reaches each hold (it marks it deleted, and its finalizer keeps
	// it), and the namespace stays: without the hold, the empty namespace would be finalized
	// right after. One deadline, 25s after the hold point took the CREATE, covers both holds,
	// inside the webhook's 30 seconds that started then: this waits on the namespace
	// controller, not on a span of time.
	reached := heldAt.Add(25 * time.Second)
	for _, ns := range []string{app, exec} {
		for {
			rb := &rbacv1.RoleBinding{}
			if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: barrier.HoldName}, rb); err != nil {
				t.Fatalf("the hold of %s: %v", ns, err)
			}
			if rb.DeletionTimestamp != nil {
				break
			}
			if time.Now().After(reached) {
				t.Fatalf("the namespace controller did not reach the hold of %s within 25s of the hold point holding the CREATE", ns)
			}
			time.Sleep(200 * time.Millisecond)
		}
		if gone(t, ns) {
			t.Fatalf("namespace %s was finalized while the operator held it and a CREATE in it was pending", ns)
		}
	}

	release()
	within(t, "the end of the held CREATE", time.Minute, created)
	if createErr != nil {
		t.Fatalf("the held CREATE was not stored: %v", createErr)
	}
	if open, err := w.ResolvePending(ctx); err != nil {
		t.Fatal(err)
	} else if len(open) != 0 {
		t.Fatalf("the stored CREATE is still pending: %+v", open)
	}
	// The operator ends the environment as soon as a listing of each held namespace finds
	// nothing but the hold, and releases the holds.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		err := verifier().Finish(ctx, writes(), env)
		if err == nil {
			break
		}
		if !errors.Is(err, barrier.ErrNotAbsent) || time.Now().After(deadline) {
			t.Fatalf("the end of the environment after the drain: %v", err)
		}
		time.Sleep(time.Second)
	}
	ended := time.Now()
	waitGone(t, exec, 2*time.Minute)
	waitGone(t, app, 2*time.Minute)
	// The held time the namespace alert's threshold is weighed against
	// (prometheusrule-delivery.yaml).
	t.Logf("the namespaces were held %s after their deletion; gone %s after the end of the environment",
		ended.Sub(deleted).Round(time.Second), time.Since(ended).Round(time.Second))
	orphan, err := adminDyn.Resource(analysisRuns).Namespace(exec).Get(ctx, "step-1", metav1.GetOptions{})
	if err == nil {
		t.Fatalf("the AnalysisRun %s (attempt UID %s) outlived the deletion of %s in its gone namespace", orphan.GetUID(), attempt.UID, env)
	}
	if !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

// pendingFor waits for the barrier's record of env to hold a pending CREATE of an
// AnalysisRun in ns. A failed read of the record fails at once: only reads that succeeded
// count as not finding it.
func pendingFor(ctx context.Context, env, ns string, wait time.Duration) (barrier.Attempt, error) {
	deadline := time.Now().Add(wait)
	for {
		r, err := writes().Get(ctx, env)
		if err != nil {
			return barrier.Attempt{}, fmt.Errorf("read the record of %s: %w", env, err)
		}
		for _, a := range r.Pending {
			if a.Resource == "analysisruns" && a.Namespace == ns {
				return a, nil
			}
		}
		if time.Now().After(deadline) {
			return barrier.Attempt{}, fmt.Errorf("the barrier never put the AnalysisRun CREATE on record (%d reads of the record found it missing)", len(r.Pending))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// waitGone waits for a namespace to be finalized.
func waitGone(t *testing.T, ns string, wait time.Duration) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !gone(t, ns) {
		if time.Now().After(deadline) {
			t.Fatalf("namespace %s was not finalized within %s", ns, wait)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// gone reports whether a namespace no longer exists.
func gone(t *testing.T, ns string) bool {
	t.Helper()
	err := admin.Get(context.Background(), client.ObjectKey{Name: ns}, &corev1.Namespace{})
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return false
}

// An object stored in a namespace already gone can still be deleted. Without holds (this
// environment takes none), the empty namespace is finalized while the operator's CREATE is
// held after admission, and the CREATE is then stored in the gone namespace. The deletions
// webhook selects no namespace by label, because the API server would answer 404 for the
// namespace before it reached the object: the administrator's DELETE of the orphan succeeds.
func TestObjectStoredInAGoneNamespaceCanBeDeleted(t *testing.T) {
	ctx := context.Background()
	env := "orphan-" + runID
	ns, err := unheldNamespace(ctx, "orphan", env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, env, 1, ns); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: env, Generation: 1, Audit: auditLog}
	held, release := holds.arm(ns)
	t.Cleanup(release)
	created := make(chan struct{})
	var createErr error
	go func() {
		defer close(created)
		_, createErr = w.Create(ctx, analysisRun(ns, "orphan"))
	}()
	within(t, "the CREATE of the AnalysisRun reaching the hold point", time.Minute, held)
	// The webhooks run in parallel: the namespace goes only once the barrier admitted the
	// CREATE, which reads the namespace.
	if _, err := pendingFor(ctx, env, ns, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	waitGone(t, ns, 20*time.Second)
	release()
	within(t, "the end of the held CREATE", time.Minute, created)
	if createErr != nil {
		t.Fatalf("the held CREATE was not stored in the gone namespace: %v", createErr)
	}
	orphan, err := adminDyn.Resource(analysisRuns).Namespace(ns).Get(ctx, "orphan", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the AnalysisRun stored in the gone namespace %s: %v", ns, err)
	}
	uid := orphan.GetUID()
	if err := adminDyn.Resource(analysisRuns).Namespace(ns).Delete(ctx, "orphan", metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil {
		t.Fatalf("the administrator's DELETE of the orphan in the gone namespace %s: %v", ns, err)
	}
}
