// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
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

// The operator creates the AnalysisRun of a canary step in the environment's execution
// namespace, and the CREATE is held after admission while the environment closes and its
// namespaces are deleted. The CREATE is on the barrier's record, so the environment is not
// deleted while it is held. Once it ends, the end needs the AnalysisRun gone: none is left
// after the ACK (GAnalysisBarrier).
func TestAnalysisRunNeverOutlivesDeletion(t *testing.T) {
	ctx := context.Background()
	env := "analysis-" + runID
	app, err := namespace(ctx, "analysis-app", env)
	if err != nil {
		t.Fatal(err)
	}
	exec, err := namespace(ctx, "analysis-exec", env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, env, 1, app, exec); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: env, Generation: 1}

	held, release := holds.arm()
	t.Cleanup(release)
	created := make(chan struct{})
	var createErr error
	go func() {
		defer close(created)
		_, createErr = w.Create(ctx, analysisRun(exec, "step-1"))
	}()
	within(t, "the CREATE of the AnalysisRun reaching the hold point", time.Minute, held)

	// The webhooks run in parallel: the barrier answers while the hold point holds.
	onRecord := make(chan struct{})
	go func() {
		defer close(onRecord)
		for {
			r, err := writes().Get(ctx, env)
			if err == nil {
				for _, a := range r.Pending {
					if a.Resource == "analysisruns" && a.Namespace == exec {
						return
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	select {
	case <-onRecord:
	case <-time.After(15 * time.Second):
		t.Fatal("the barrier never put the AnalysisRun CREATE on record")
	}

	if err := writes().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{app, exec} {
		if err := admin.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifier().Finish(ctx, writes(), env); !errors.Is(err, barrier.ErrNotDrained) {
		t.Fatalf("the environment ended with the AnalysisRun CREATE held: %v", err)
	}

	release()
	within(t, "the end of the held CREATE", time.Minute, created)
	t.Logf("the held CREATE ended: %v", createErr)
	open, err := w.ResolvePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the ended CREATE is still pending: %+v", open)
	}

	// The namespace controller removes the AnalysisRun if it was stored while the namespace
	// was terminating. One stored after the namespace was gone is an orphan, which the end
	// must still see; the test removes it as an administrator would.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		err := verifier().Finish(ctx, writes(), env)
		if err == nil {
			break
		}
		if !errors.Is(err, barrier.ErrNotAbsent) {
			t.Fatalf("the end of the environment: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the environment did not end within three minutes: %v", err)
		}
		if gone(t, exec) {
			err := dyn.Resource(analysisRuns).Namespace(exec).Delete(ctx, "step-1", metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Second)
	}
	left, err := dyn.Resource(analysisRuns).Namespace(exec).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(left.Items) > 0 {
		t.Fatalf("an AnalysisRun outlived the deletion of %s: %s", env, left.Items[0].GetName())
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
