// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	webhookutil "k8s.io/apiserver/pkg/util/webhook"
)

// The barrier's own answer is lost: its record write is slow, the API server's call to it
// times out, and the API server refuses the CREATE with the dispatcher's 500. The operator
// settles that answer when the attempt is not on record yet; the barrier's write then lands
// (#1246). Nothing was stored, and no later answer exists: that write must not hold the
// attempt pending.
func TestTheBarriersLateRecordOfAnAnswerAlreadySettledIsRefused(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "late-admission")
	store := adminStore()
	const id = "0123456789abcdef0123456789abcdef"
	answer := apierrors.NewInternalError(&webhookutil.ErrCallingWebhook{
		WebhookName: "barrier.runtime.getloopscale.com",
		Reason:      fmt.Errorf("failed to call webhook: %w", context.DeadlineExceeded),
		Status:      apierrors.NewInternalError(context.DeadlineExceeded),
	})
	ev, ok := barrier.FromAnswer(id, answer)
	if !ok {
		t.Fatal("the dispatcher's refusal is not evidence")
	}
	if err := store.Resolve(ctx, env, ev); err != nil {
		t.Fatalf("the operator settles the answer of an attempt not on record yet: %v", err)
	}
	late := barrier.Attempt{ID: id, Writer: operatorName, Verb: barrier.VerbCreate, Version: "v1", Resource: "configmaps",
		Namespace: env, Name: "late", Generation: 1}
	err := store.Admit(ctx, env, late)
	if got := record(t, env).Pending[id]; got.ID != "" {
		t.Fatalf("the barrier's late record holds attempt %s pending after its answer was settled (admit: %v): %+v", id, err, got)
	}
	if !errors.Is(err, barrier.ErrSettled) {
		t.Fatalf("the barrier's late record of a settled attempt: %v, want ErrSettled", err)
	}
	deleteEnvironment(t, env)
}

// What was settled stays on record only while a late write of the attempt could land: a new
// generation refuses the attempts of the one before on their generation, and drops it.
func TestANewGenerationDropsWhatWasSettled(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "settled-generation")
	store := adminStore()
	const id = "fedcba9876543210fedcba9876543210"
	ev, ok := barrier.FromAnswer(id, apierrors.NewInternalError(&webhookutil.ErrCallingWebhook{
		WebhookName: "barrier.runtime.getloopscale.com", Reason: context.DeadlineExceeded,
		Status: apierrors.NewInternalError(context.DeadlineExceeded),
	}))
	if !ok {
		t.Fatal("the dispatcher's refusal is not evidence")
	}
	if err := store.Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	if _, kept := record(t, env).Settled[id]; !kept {
		t.Fatalf("the record does not keep attempt %s as settled", id)
	}
	if err := store.Advance(ctx, env, 2); err != nil {
		t.Fatal(err)
	}
	if s := record(t, env).Settled; len(s) != 0 {
		t.Fatalf("the new generation kept what was settled: %v", s)
	}
	late := barrier.Attempt{ID: id, Writer: operatorName, Verb: barrier.VerbCreate, Version: "v1", Resource: "configmaps",
		Namespace: env, Name: "late", Generation: 1}
	if err := store.Admit(ctx, env, late); !errors.Is(err, barrier.ErrStaleGeneration) {
		t.Fatalf("the late record of an attempt of the generation before: %v, want ErrStaleGeneration", err)
	}
	deleteEnvironment(t, env)
}

// The cleanup CREATE of a closing record is admitted with no generation: a new generation
// must not drop its settlement, or the barrier's late write of it would hold the drained
// record pending for good.
func TestAClosingRecordKeepsWhatWasSettledForTheCleanup(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "settled-cleanup")
	store := adminStore()
	if err := store.Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkCleanup(ctx, env, env); err != nil {
		t.Fatal(err)
	}
	const id = "00112233445566778899aabbccddeeff"
	if err := store.Resolve(ctx, env, settledAnswer(t, id)); err != nil {
		t.Fatal(err)
	}
	if err := store.Advance(ctx, env, 2); err != nil {
		t.Fatal(err)
	}
	late := barrier.Attempt{ID: id, Writer: operatorName, Verb: barrier.VerbCreate, Version: "v1", Resource: "namespaces", Name: env}
	err := store.AdmitCleanup(ctx, env, late)
	if got := record(t, env).Pending[id]; got.ID != "" {
		t.Fatalf("the barrier's late record of the settled cleanup CREATE holds it pending (admit: %v): %+v", err, got)
	}
	if !errors.Is(err, barrier.ErrSettled) {
		t.Fatalf("the late record of the settled cleanup CREATE: %v, want ErrSettled", err)
	}
	deleteEnvironment(t, env)
}

// Only the operator's own answer that the admission chain refused the request is settled: a
// refusal of the barrier never recorded anything, and the audit log is read for attempts on
// record only.
func TestOnlyTheAdmissionChainsAnswerIsSettled(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "settled-only")
	store := adminStore()
	refused, ok := barrier.FromAnswer("a404", apierrors.NewNotFound(schema.GroupResource{Resource: "configmaps"}, "cm"))
	if !ok {
		t.Fatal("a 404 is not evidence")
	}
	audit := barrier.Evidence{Attempt: "audited", Kind: barrier.EvidenceAudit, Code: 500, Admission: true}
	for _, ev := range []barrier.Evidence{refused, audit} {
		if err := store.Resolve(ctx, env, ev); err != nil {
			t.Fatal(err)
		}
	}
	if s := record(t, env).Settled; len(s) != 0 {
		t.Fatalf("settled %v: only the operator's answer of the admission chain is", s)
	}
	deleteEnvironment(t, env)
}

// A webhook that is down refuses every retry, each one a new attempt: the record keeps no
// more settled attempts than its bound, and says so, instead of growing until etcd refuses it.
func TestTheSettledAttemptsOfARecordAreBounded(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "settled-bound")
	store := adminStore()
	store.MaxSettled = 2
	for _, id := range []string{"s1", "s2"} {
		if err := store.Resolve(ctx, env, settledAnswer(t, id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Resolve(ctx, env, settledAnswer(t, "s3")); !errors.Is(err, barrier.ErrSettledFull) {
		t.Fatalf("a settlement past the bound: %v, want ErrSettledFull", err)
	}
	if s := record(t, env).Settled; len(s) != 2 {
		t.Fatalf("the record holds %d settled attempts, want the bound, 2: %v", len(s), s)
	}
	deleteEnvironment(t, env)
}

// The close drops what was settled: Admit refuses by the phase from then on, and the bound
// is left whole to the cleanup CREATEs.
func TestTheCloseDropsWhatWasSettled(t *testing.T) {
	ctx := context.Background()
	env := environment(t, "settled-close")
	store := adminStore()
	if err := store.Resolve(ctx, env, settledAnswer(t, "before-close")); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if s := record(t, env).Settled; len(s) != 0 {
		t.Fatalf("the closing record kept what was settled while open: %v", s)
	}
	deleteEnvironment(t, env)
}

// settledAnswer is the dispatcher's refusal of attempt id, as the operator gets it.
func settledAnswer(t *testing.T, id string) barrier.Evidence {
	t.Helper()
	ev, ok := barrier.FromAnswer(id, apierrors.NewInternalError(&webhookutil.ErrCallingWebhook{
		WebhookName: "barrier.runtime.getloopscale.com", Reason: context.DeadlineExceeded,
		Status: apierrors.NewInternalError(context.DeadlineExceeded),
	}))
	if !ok {
		t.Fatal("the dispatcher's refusal is not evidence")
	}
	return ev
}
