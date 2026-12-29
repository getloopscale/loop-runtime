// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// A later webhook of the admission chain fails after the barrier recorded the operator's
// CREATE (#1246). The API server answers 500 before storage runs, so nothing is stored; that
// answer ends the attempt, with no audit log, and the next CREATE of the name goes through.
func TestAnAdmissionRefusalAfterTheBarrierEndsTheAttempt(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "admission")
	w := writer(t, env)
	w.Audit = nil
	breakWrite(t, "refused")
	id, err := w.Create(ctx, configMap(env, "refused"))
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Code != http.StatusInternalServerError {
		t.Fatalf("the CREATE should have been refused with a 500 by the admission chain, got %v", err)
	}
	if got := record(t, env).Pending[id]; got.ID != "" {
		t.Fatalf("the answer of the admission chain did not end attempt %s: %+v", id, got)
	}
	open, err := w.ResolvePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("attempts still pending after the admission refusal: %+v", open)
	}
	if _, err := w.Create(ctx, configMap(env, "refused")); err != nil {
		t.Fatalf("the next CREATE of the name: %v", err)
	}
	deleteEnvironment(t, env)
}
