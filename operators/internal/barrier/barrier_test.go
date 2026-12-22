// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// Every test runs its scenario twice: with the barrier as built, where the property must
// hold, and with one decision of the barrier replaced by a mutant, where the test must see
// the property break. A mutant the test does not catch fails the test: the scenario would
// not be exercising the guard.

func adminStore() *barrier.Store { return &barrier.Store{Client: admin, Namespace: platformNamespace} }

func configMap(env, name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: env, Name: name}}
}

func wait(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// lateCreate sends the operator's CREATE of name: the holding webhook keeps it in the API
// server after the barrier admitted it, and the fault takes its answer away from the
// operator. It returns the attempt, the release of the held request and the end of it.
func lateCreate(t *testing.T, w *barrier.Writer, name string, f faultKind) (barrier.Attempt, func(), <-chan struct{}) {
	t.Helper()
	reached, release := holdCreate(t, name)
	done := injectFault(t, w.Environment, f)
	id, err := w.Create(context.Background(), configMap(w.Environment, name))
	if err == nil {
		t.Fatalf("the CREATE of %s got its answer through the injected fault", name)
	}
	if ev, ok := barrier.FromAnswer(id, err); ok {
		t.Fatalf("the injected answer %v is evidence (%s)", err, ev)
	}
	wait(t, "the held CREATE of "+name, reached)
	waitFor(t, "the admission of "+name, func() bool { return len(pendingFor(t, w.Environment, name)) == 1 })
	a := pendingFor(t, w.Environment, name)[0]
	if a.ID != id {
		t.Fatalf("pending attempt %s, the operator sent %s", a.ID, id)
	}
	return a, release, done
}

// deleteThenLand closes the environment and tries to mark it deleted with mark. When that
// succeeds, it lets the held CREATE go on and returns the violation if the CREATE stored its
// object after the environment was deleted. When it fails, the error is returned.
func deleteThenLand(t *testing.T, env, name string, mark func() error, release func(), done <-chan struct{}) (string, error) {
	t.Helper()
	ctx := context.Background()
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	before := exists(t, env, name)
	if err := mark(); err != nil {
		return "", err
	}
	release()
	wait(t, "the end of the held CREATE", done)
	if !before && exists(t, env, name) {
		return fmt.Sprintf("%s/%s was stored after the environment was marked Deleted", env, name), nil
	}
	return "", nil
}

// dropPending removes an attempt from the record without evidence: the mutant of every
// resolution rule.
func dropPending(t *testing.T, env, id string) {
	t.Helper()
	ctx := context.Background()
	cm := &corev1.ConfigMap{}
	if err := admin.Get(ctx, clientKey(barrier.Name(env)), cm); err != nil {
		t.Fatal(err)
	}
	delete(cm.Data, "pending."+id)
	if err := admin.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
}

// lateCreateScenario runs a late CREATE through resolve, then the deletion. With the
// barrier's own resolution it checks the attempt stays pending, the deletion waits, and the
// environment is deleted once the CREATE ends and its stored UID resolves it. It returns the
// violation a mutant resolution leads to.
func lateCreateScenario(t *testing.T, f faultKind, resolve func(w *barrier.Writer, a barrier.Attempt)) string {
	t.Helper()
	env := environment(t, "late")
	w := writer(t, env)
	a, release, done := lateCreate(t, w, "late", f)
	resolve(w, a)
	violation, err := deleteThenLand(t, env, a.Name, func() error { return adminStore().MarkDeleted(context.Background(), env) }, release, done)
	if err == nil {
		return violation
	}
	if !errors.Is(err, barrier.ErrNotDrained) {
		t.Fatal(err)
	}
	release()
	wait(t, "the end of the held CREATE", done)
	open, err := w.ResolvePending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the stored CREATE is still pending: %+v", open)
	}
	if err := adminStore().MarkDeleted(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	return ""
}

// ownResolution is the barrier's resolution: the pending attempt must survive it.
func ownResolution(t *testing.T) func(*barrier.Writer, barrier.Attempt) {
	return func(w *barrier.Writer, a barrier.Attempt) {
		open, err := w.ResolvePending(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(open) != 1 || open[0].ID != a.ID {
			t.Fatalf("the late CREATE %s should stay pending, open: %+v", a.ID, open)
		}
		t.Logf("pending as expected: %s", open[0].Missing)
	}
}

func checkMutant(t *testing.T, guard, violation string) {
	t.Helper()
	if violation == "" {
		t.Fatalf("mutant %s: the scenario saw no violation, so it does not exercise the guard", guard)
	}
	t.Logf("mutant %s caught: %s", guard, violation)
}

// The operator loses the answer of an admitted CREATE. Nothing it observed ends the attempt,
// so it stays pending and the environment is not deleted under it. Mutant: the resolution
// takes the API server's result as known and drops the attempt.
func TestResolutionNeedsDeliveredEvidence(t *testing.T) {
	if v := lateCreateScenario(t, loseAnswer, ownResolution(t)); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "resolution without delivered evidence", lateCreateScenario(t, loseAnswer, func(w *barrier.Writer, a barrier.Attempt) {
		dropPending(t, w.Environment, a.ID)
	}))
}

// The operator gets a 504 while the API server still runs the CREATE. The 504 ends nothing.
// Mutant: a 5xx is taken as the end of the attempt.
func TestTimeoutIsNotProof(t *testing.T) {
	if v := lateCreateScenario(t, answerTimeout, ownResolution(t)); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "5xx as proof", lateCreateScenario(t, answerTimeout, func(w *barrier.Writer, a barrier.Attempt) {
		// The operator saw HTTP 504 for this attempt and concludes it ended.
		dropPending(t, w.Environment, a.ID)
	}))
}

// A consistent read before the CREATE is stored finds no object. Absence ends nothing: only
// the UID recorded for the attempt does. Mutant: absence is taken as proof.
func TestAbsenceReadBeforeStorageIsNotProof(t *testing.T) {
	if v := lateCreateScenario(t, loseAnswer, func(w *barrier.Writer, a barrier.Attempt) {
		if exists(t, w.Environment, a.Name) {
			t.Fatalf("%s exists before the held CREATE was released", a.Name)
		}
		if ev, ok := barrier.FromRead(a, nil); ok {
			t.Fatalf("absence is evidence: %s", ev)
		}
		ownResolution(t)(w, a)
	}); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "absence as proof", lateCreateScenario(t, loseAnswer, func(w *barrier.Writer, a barrier.Attempt) {
		if !exists(t, w.Environment, a.Name) {
			dropPending(t, w.Environment, a.ID)
		}
	}))
}

// The first CREATE of an object is held with its answer lost; the environment closes; a
// retry of the same object is refused. The refusal is a definite answer, but of another
// attempt: it never ends the first. Mutant: evidence about any attempt on the object ends
// every pending attempt on it.
func TestEvidenceOfAnotherAttemptNeverEndsAPendingCreate(t *testing.T) {
	scenario := func(mutant bool) string {
		env := environment(t, "retry")
		w := writer(t, env)
		first, release, done := lateCreate(t, w, "retried", loseAnswer)
		ctx := context.Background()
		mark := func() error {
			retry, err := w.Create(ctx, configMap(env, "retried"))
			if !apierrors.IsForbidden(err) {
				t.Fatalf("the retry after the close was not refused: %v", err)
			}
			ev, ok := barrier.FromAnswer(retry, err)
			if !ok {
				t.Fatalf("the refusal of the retry is not a definite answer: %v", err)
			}
			if mutant {
				for _, a := range pendingFor(t, env, "retried") {
					dropPending(t, env, a.ID)
				}
			} else if err := adminStore().Resolve(ctx, env, ev); err != nil {
				t.Fatal(err)
			}
			if got := pendingFor(t, env, "retried"); !mutant && (len(got) != 1 || got[0].ID != first.ID) {
				t.Fatalf("the first attempt %s should still be pending, the record has %+v", first.ID, got)
			}
			return adminStore().MarkDeleted(ctx, env)
		}
		v, err := deleteThenLand(t, env, "retried", mark, release, done)
		if err != nil && !errors.Is(err, barrier.ErrNotDrained) {
			t.Fatal(err)
		}
		return v
	}
	if v := scenario(false); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "evidence of another attempt", scenario(true))
}

// The webhook reads the record, then the environment closes before the webhook's update
// lands. The update is conditional on the version read, so it conflicts, the webhook reads
// again, finds the environment closing and refuses the write. Mutant: the webhook's update
// is not conditional.
func TestAdmissionAfterCloseIsRefused(t *testing.T) {
	scenario := func(blind bool) string {
		env := environment(t, "cas")
		reached, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		records.Store(env, &barrier.Store{Namespace: platformNamespace, Client: hookedClient{Client: admin, blind: blind, before: func() {
			once.Do(func() {
				close(reached)
				<-release
			})
		}}})
		t.Cleanup(func() { records.Delete(env) })
		w := writer(t, env)
		answer := make(chan error, 1)
		go func() {
			_, err := w.Create(context.Background(), configMap(env, "admitted"))
			answer <- err
		}()
		wait(t, "the webhook between its read and its update", reached)
		if err := adminStore().Close(context.Background(), env); err != nil {
			t.Fatal(err)
		}
		close(release)
		var err error
		select {
		case err = <-answer:
		case <-time.After(30 * time.Second):
			t.Fatal("the CREATE did not end")
		}
		r := record(t, env)
		if !blind && !apierrors.IsForbidden(err) {
			t.Fatalf("the CREATE after the close was not refused: %v", err)
		}
		if exists(t, env, "admitted") {
			return fmt.Sprintf("%s/admitted was stored after the environment closed (record now %s, %d pending)", env, r.Phase, len(r.Pending))
		}
		if err := adminStore().MarkDeleted(context.Background(), env); err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if v := scenario(false); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "unconditional admission", scenario(true))
}

// The resolution of a stored CREATE reads the record; before its update lands, the webhook
// admits another attempt. The resolution's update is conditional, so it conflicts and is
// decided again on the new record: the new attempt stays pending. Mutant: the resolution's
// update is not conditional, and it writes back the record it read.
func TestResolutionLosesToAConcurrentAdmission(t *testing.T) {
	scenario := func(blind bool) string {
		env := environment(t, "resolve")
		w := writer(t, env)
		a, release, done := lateCreate(t, w, "first", loseAnswer)
		release()
		wait(t, "the end of the first CREATE", done)
		var second barrier.Attempt
		var once sync.Once
		w.Record = &barrier.Store{Namespace: platformNamespace, Client: hookedClient{Client: operatorClient(t), blind: blind, before: func() {
			once.Do(func() {
				// The second attempt is admitted between the resolution's read and its update.
				other := writer(t, env)
				second, _, _ = lateCreate(t, other, "second", loseAnswer)
			})
		}}}
		open, err := w.ResolvePending(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		r := record(t, env)
		if _, ok := r.Pending[a.ID]; ok {
			t.Fatalf("the stored CREATE %s is still pending (open %+v)", a.ID, open)
		}
		if _, ok := r.Pending[second.ID]; !ok {
			return fmt.Sprintf("attempt %s was admitted and is no longer on record", second.ID)
		}
		return ""
	}
	if v := scenario(false); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "unconditional resolution", scenario(true))
}

// The environment closes with an admitted CREATE in flight. It is not deleted until the
// CREATE ends. Mutant: the deletion does not wait for pending writes.
func TestDeletionWaitsForEveryPendingWrite(t *testing.T) {
	scenario := func(mutant bool) string {
		env := environment(t, "drain")
		w := writer(t, env)
		a, release, done := lateCreate(t, w, "inflight", loseAnswer)
		ctx := context.Background()
		mark := func() error {
			if !mutant {
				return adminStore().MarkDeleted(ctx, env)
			}
			cm := &corev1.ConfigMap{}
			if err := admin.Get(ctx, clientKey(barrier.Name(env)), cm); err != nil {
				t.Fatal(err)
			}
			cm.Data["phase"] = string(barrier.PhaseDeleted)
			return admin.Update(ctx, cm)
		}
		v, err := deleteThenLand(t, env, a.Name, mark, release, done)
		if mutant {
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		if !errors.Is(err, barrier.ErrNotDrained) {
			t.Fatalf("the environment was deleted with %s pending (%v)", a.ID, err)
		}
		release()
		wait(t, "the end of the held CREATE", done)
		if open, err := w.ResolvePending(ctx); err != nil || len(open) != 0 {
			t.Fatalf("after the CREATE ended: open %+v, error %v", open, err)
		}
		if err := adminStore().MarkDeleted(ctx, env); err != nil {
			t.Fatal(err)
		}
		return ""
	}
	if v := scenario(false); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "deletion without drain", scenario(true))
}

// An attempt whose answer was lost ends on the audit log's record of its request, and on
// nothing else when the object it stored is gone before any read.
func TestLostAnswerEndsOnTheAuditLog(t *testing.T) {
	env := environment(t, "audit")
	w := writer(t, env)
	a, release, done := lateCreate(t, w, "audited", loseAnswer)
	release()
	wait(t, "the end of the held CREATE", done)
	if err := admin.Delete(context.Background(), configMap(env, "audited")); err != nil {
		t.Fatal(err)
	}
	if ev, ok := barrier.FromRead(a, nil); ok {
		t.Fatalf("the absence of a deleted object is evidence: %s", ev)
	}
	open, err := w.ResolvePending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the audit log did not end the CREATE: %+v", open)
	}
}

// A new generation takes over: from the moment it is on record, an attempt of the old one is
// refused. Mutant: the record does not compare generations.
func TestAttemptOfAnOlderGenerationIsRefused(t *testing.T) {
	scenario := func(mutant bool) string {
		env := environment(t, "generation")
		ctx := context.Background()
		if err := adminStore().Advance(ctx, env, 2); err != nil {
			t.Fatal(err)
		}
		if mutant {
			// The record no longer says which generation writes: every attempt matches.
			cm := &corev1.ConfigMap{}
			if err := admin.Get(ctx, clientKey(barrier.Name(env)), cm); err != nil {
				t.Fatal(err)
			}
			cm.Data["generation"] = "1"
			if err := admin.Update(ctx, cm); err != nil {
				t.Fatal(err)
			}
		}
		old := writer(t, env) // generation 1
		_, err := old.Create(ctx, configMap(env, "stale"))
		if err == nil {
			return fmt.Sprintf("%s/stale was written by generation 1 after generation 2 took over", env)
		}
		if !apierrors.IsForbidden(err) {
			t.Fatal(err)
		}
		return ""
	}
	if v := scenario(false); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "no generation check", scenario(true))
}

// An update is conditional on the resourceVersion it read. Held with its answer lost, it
// stays pending while the object still holds that version: the object's UID, which existed
// before the update, proves nothing. Once the version moves, the update can no longer be
// stored, and that ends it. Mutant: the object's own UID is taken as proof of the update.
func TestPreexistingUIDNeverProvesAnUpdate(t *testing.T) {
	scenario := func(mutant bool) string {
		env := environment(t, "update")
		ctx := context.Background()
		w := writer(t, env)
		cm := configMap(env, "updated")
		if _, err := w.Create(ctx, cm); err != nil {
			t.Fatal(err)
		}
		reached, release := holdCreate(t, "updated")
		done := injectFault(t, env, loseAnswer)
		cm.Data = map[string]string{"step": "late"}
		id, err := w.Update(ctx, cm)
		if err == nil {
			t.Fatal("the update got its answer through the injected fault")
		}
		wait(t, "the held update", reached)
		waitFor(t, "the admission of the update", func() bool { return len(pendingFor(t, env, "updated")) == 1 })
		a := pendingFor(t, env, "updated")[0]
		if a.ID != id || a.Verb != barrier.VerbUpdate || a.ResourceVersion == "" {
			t.Fatalf("pending %+v, the operator sent update %s", a, id)
		}
		live := &corev1.ConfigMap{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(cm), live); err != nil {
			t.Fatal(err)
		}
		if ev, ok := barrier.FromRead(a, live); ok {
			t.Fatalf("the object at the update's own precondition is evidence: %s", ev)
		}
		if mutant {
			if live.UID == a.UID {
				dropPending(t, env, a.ID)
			}
		} else if open, err := w.ResolvePending(ctx); err != nil || len(open) != 1 {
			t.Fatalf("the held update should stay pending: open %+v, error %v", open, err)
		}
		v, err := deleteThenLand(t, env, "updated", func() error { return adminStore().MarkDeleted(ctx, env) }, release, done)
		if mutant {
			if err != nil {
				t.Fatal(err)
			}
			// deleteThenLand looks for a CREATE; an update lands as a new version.
			after := &corev1.ConfigMap{}
			if err := admin.Get(ctx, client.ObjectKeyFromObject(cm), after); err != nil {
				t.Fatal(err)
			}
			if after.ResourceVersion != live.ResourceVersion {
				return fmt.Sprintf("%s/updated was updated (%s to %s) after the environment was marked Deleted", env, live.ResourceVersion, after.ResourceVersion)
			}
			return v
		}
		if !errors.Is(err, barrier.ErrNotDrained) {
			t.Fatalf("the environment was deleted with the update pending (%v)", err)
		}
		release()
		wait(t, "the end of the held update", done)
		if open, err := w.ResolvePending(ctx); err != nil || len(open) != 0 {
			t.Fatalf("after the update ended: open %+v, error %v", open, err)
		}
		return ""
	}
	if v := scenario(false); v != "" {
		t.Fatal(v)
	}
	checkMutant(t, "preexisting UID as proof", scenario(true))
}
