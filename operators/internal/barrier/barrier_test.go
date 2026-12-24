// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// These are the positive controls: the barrier as built keeps each property. The negative
// controls are in mutation_test.go: each guard of the production code, broken in turn, must
// make the test that names it fail.

func adminStore() *barrier.Store {
	return &barrier.Store{Client: admin, Namespace: platformNamespace, Exempt: harnessExempt()}
}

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

// held is a write of the operator the API server holds: the attempt on record, the answer
// the operator got, the release of the request and its end.
type held struct {
	barrier.Attempt
	answer  error
	release func()
	done    <-chan struct{}
}

// heldWrite sends write as the operator: the holding webhook keeps the request in the API
// server after the barrier admitted it, and the fault takes its answer away from the
// operator.
func heldWrite(t *testing.T, env, name string, f faultKind, write func() (string, error)) held {
	t.Helper()
	reached, release := holdCreate(t, name)
	done := injectFault(t, env, f)
	id, err := write()
	if err == nil {
		t.Fatalf("the write of %s got its answer through the injected fault", name)
	}
	if ev, ok := barrier.FromAnswer(id, err); ok {
		t.Fatalf("the injected answer %v is evidence (%s)", err, ev)
	}
	wait(t, "the held write of "+name, reached)
	waitFor(t, "the admission of "+name, func() bool { return len(pendingFor(t, env, name)) == 1 })
	a := pendingFor(t, env, name)[0]
	if a.ID != id {
		t.Fatalf("pending attempt %s, the operator sent %s", a.ID, id)
	}
	return held{Attempt: a, answer: err, release: release, done: done}
}

func lateCreate(t *testing.T, w *barrier.Writer, name string, f faultKind) held {
	t.Helper()
	return heldWrite(t, w.Environment, name, f, func() (string, error) {
		return w.Create(context.Background(), configMap(w.Environment, name))
	})
}

// stillPending resolves what the writer can and requires a to stay pending.
func stillPending(t *testing.T, w *barrier.Writer, a barrier.Attempt) {
	t.Helper()
	open, err := w.ResolvePending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].ID != a.ID {
		t.Fatalf("attempt %s should stay pending, open: %+v", a.ID, open)
	}
	t.Logf("pending as expected: %s", open[0].Missing)
}

// notDeletable closes the environment and requires the deletion to wait for a.
func notDeletable(t *testing.T, env string, a barrier.Attempt) {
	t.Helper()
	ctx := context.Background()
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := verifier(t).Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotDrained) {
		t.Fatalf("the environment was deleted with %s pending (%v)", a.ID, err)
	}
}

// endAndDelete lets the held write end, resolves it on what the writer can read and deletes
// the environment.
func endAndDelete(t *testing.T, w *barrier.Writer, release func(), done <-chan struct{}) {
	t.Helper()
	end(t, w, release, done)
	deleteEnvironment(t, w.Environment)
}

// end lets the held write end and resolves it on what the writer can read.
func end(t *testing.T, w *barrier.Writer, release func(), done <-chan struct{}) {
	t.Helper()
	ctx := context.Background()
	release()
	wait(t, "the end of the held write", done)
	open, err := w.ResolvePending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the ended write is still pending: %+v", open)
	}
}

// The operator loses the answer of an admitted CREATE. Nothing it observed ends the attempt:
// it stays pending and the environment is not deleted under it.
func TestResolutionNeedsDeliveredEvidence(t *testing.T) {
	env := environment(t, "lost")
	w := writer(t, env)
	h := lateCreate(t, w, "lost", loseAnswer)
	a, release, done := h.Attempt, h.release, h.done
	stillPending(t, w, a)
	notDeletable(t, env, a)
	endAndDelete(t, w, release, done)
}

// The operator gets a 504 while the API server still runs the CREATE. The 504 ends nothing.
func TestTimeoutIsNotProof(t *testing.T) {
	env := environment(t, "timeout")
	w := writer(t, env)
	h := lateCreate(t, w, "timeout", answerTimeout)
	a, release, done := h.Attempt, h.release, h.done
	var status apierrors.APIStatus
	if err := h.answer; !errors.As(err, &status) || status.Status().Code != http.StatusGatewayTimeout {
		t.Fatalf("the operator should have received a 504, got %v", err)
	}
	stillPending(t, w, a)
	notDeletable(t, env, a)
	endAndDelete(t, w, release, done)
}

// A consistent read before the CREATE is stored finds no object. Absence ends nothing: only
// the UID recorded for the attempt does.
func TestAbsenceReadBeforeStorageIsNotProof(t *testing.T) {
	env := environment(t, "absent")
	w := writer(t, env)
	w.Audit = nil // only the read decides
	h := lateCreate(t, w, "absent", loseAnswer)
	a, release, done := h.Attempt, h.release, h.done
	if exists(t, env, a.Name) {
		t.Fatalf("%s exists before the held CREATE was released", a.Name)
	}
	stillPending(t, w, a)
	notDeletable(t, env, a)
	endAndDelete(t, w, release, done)
}

// Another writer creates an object of the same name while the operator's CREATE is held. The
// object it reads has another UID: it is not the attempt's, and ends nothing.
func TestCreateOfAnotherObjectWithTheSameNameIsNotEvidence(t *testing.T) {
	env := environment(t, "clone")
	w := writer(t, env)
	w.Audit = nil
	h := lateCreate(t, w, "clone", loseAnswer)
	a, release, done := h.Attempt, h.release, h.done
	ctx := context.Background()
	other := configMap(env, "clone")
	if err := admin.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	stillPending(t, w, a)
	// The other object goes away; the held CREATE may now store its own.
	if err := admin.Delete(ctx, other); err != nil {
		t.Fatal(err)
	}
	notDeletable(t, env, a)
	end(t, w, release, done)
	if !exists(t, env, "clone") {
		t.Fatal("the held CREATE should have stored its object once the other was gone")
	}
	deleteEnvironment(t, env)
}

// The first CREATE of an object is held with its answer lost; the environment closes; a
// retry of the same object is refused. The refusal is a definite answer, but of another
// attempt: it never ends the first.
func TestEvidenceOfAnotherAttemptNeverEndsAPendingCreate(t *testing.T) {
	env := environment(t, "retry")
	w := writer(t, env)
	h := lateCreate(t, w, "retried", loseAnswer)
	a, release, done := h.Attempt, h.release, h.done
	ctx := context.Background()
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	retry, err := w.Create(ctx, configMap(env, "retried"))
	if !apierrors.IsForbidden(err) {
		t.Fatalf("the retry after the close was not refused: %v", err)
	}
	ev, ok := barrier.FromAnswer(retry, err)
	if !ok {
		t.Fatalf("the refusal of the retry is not a definite answer: %v", err)
	}
	if err := adminStore().Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	if got := pendingFor(t, env, "retried"); len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("the first attempt %s should still be pending, the record has %+v", a.ID, got)
	}
	notDeletable(t, env, a)
	endAndDelete(t, w, release, done)
}

// The webhook reads the record, then the environment closes before the webhook's update
// lands. The update is conditional on the version read, so it conflicts, the webhook reads
// again, finds the environment closing and refuses the write.
func TestAdmissionAfterCloseIsRefused(t *testing.T) {
	env := environment(t, "cas")
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	records.Store(env, &barrier.Store{Namespace: platformNamespace, Exempt: harnessExempt(), Client: hookedClient{Client: admin, before: func() {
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
	if !apierrors.IsForbidden(err) {
		t.Fatalf("the CREATE after the close was not refused: %v", err)
	}
	if exists(t, env, "admitted") {
		t.Fatal("the object was stored after the environment closed")
	}
	if r := record(t, env); r.Phase != barrier.PhaseClosing || len(r.Pending) != 0 {
		t.Fatalf("record %s with %d pending, want Closing with none", r.Phase, len(r.Pending))
	}
	deleteEnvironment(t, env)
}

// The resolution of a stored CREATE reads the record; before its update lands, the webhook
// admits another attempt. The resolution's update is conditional, so it conflicts and is
// decided again on the new record: the new attempt stays pending.
func TestResolutionLosesToAConcurrentAdmission(t *testing.T) {
	env := environment(t, "resolve")
	w := writer(t, env)
	h := lateCreate(t, w, "first", loseAnswer)
	a, release, done := h.Attempt, h.release, h.done
	release()
	wait(t, "the end of the first CREATE", done)
	var second barrier.Attempt
	var once sync.Once
	w.Record = &barrier.Store{Namespace: platformNamespace, Exempt: harnessExempt(), Client: hookedClient{Client: operatorClient(t), before: func() {
		once.Do(func() {
			// The second attempt is admitted between the resolution's read and its update.
			second = lateCreate(t, writer(t, env), "second", loseAnswer).Attempt
		})
	}}}
	if _, err := w.ResolvePending(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := record(t, env)
	if _, ok := r.Pending[a.ID]; ok {
		t.Fatalf("the stored CREATE %s is still pending", a.ID)
	}
	if _, ok := r.Pending[second.ID]; !ok {
		t.Fatalf("attempt %s was admitted and is no longer on record", second.ID)
	}
}

// The environment closes with an admitted CREATE in flight. It is not deleted until the
// CREATE ends.
func TestDeletionWaitsForEveryPendingWrite(t *testing.T) {
	env := environment(t, "drain")
	w := writer(t, env)
	h := lateCreate(t, w, "inflight", loseAnswer)
	a, release, done := h.Attempt, h.release, h.done
	notDeletable(t, env, a)
	endAndDelete(t, w, release, done)
}

// A new generation takes over: from the moment it is on record, an attempt of the old one is
// refused, and one of the new is admitted.
func TestAttemptOfAnOlderGenerationIsRefused(t *testing.T) {
	env := environment(t, "generation")
	ctx := context.Background()
	if err := adminStore().Advance(ctx, env, 2); err != nil {
		t.Fatal(err)
	}
	old := writer(t, env) // generation 1
	if _, err := old.Create(ctx, configMap(env, "stale")); !apierrors.IsForbidden(err) {
		t.Fatalf("a write of generation 1 after generation 2 took over: %v", err)
	}
	current := writer(t, env)
	current.Generation = 2
	if _, err := current.Create(ctx, configMap(env, "current")); err != nil {
		t.Fatalf("the write of the current generation was refused: %v", err)
	}
}

// An update is conditional on the resourceVersion it read. Held with its answer lost, it
// stays pending while the object still holds that version: the object's UID, which existed
// before the update, proves nothing. Once the update is stored the version moves, and that
// ends it.
func TestPreexistingUIDNeverProvesAnUpdate(t *testing.T) {
	env := environment(t, "update")
	ctx := context.Background()
	w := writer(t, env)
	w.Audit = nil // only the read decides
	cm := configMap(env, "updated")
	if _, err := w.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	cm.Data = map[string]string{"step": "late"}
	h := heldWrite(t, env, "updated", loseAnswer, func() (string, error) { return w.Update(ctx, cm) })
	a, release, done := h.Attempt, h.release, h.done
	if a.Verb != barrier.VerbUpdate || a.ResourceVersion == "" {
		t.Fatalf("pending %+v, want an update with its precondition", a)
	}
	stillPending(t, w, a)
	notDeletable(t, env, a)
	endAndDelete(t, w, release, done)
}

// The operator never sends an update without a precondition: none, zero, or zero written
// with leading zeros, which the API server reads as none.
func TestUpdateWithoutAPreconditionIsNeverSent(t *testing.T) {
	env := environment(t, "unconditional")
	ctx := context.Background()
	w := writer(t, env)
	cm := configMap(env, "unconditional")
	if _, err := w.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	for _, rv := range []string{"", "0", "00"} {
		u := cm.DeepCopy()
		u.ResourceVersion = rv
		if id, err := w.Update(ctx, u); err == nil || id != "" {
			t.Errorf("resourceVersion %q: the update was sent as attempt %q (%v)", rv, id, err)
		}
	}
	if r := record(t, env); len(r.Pending) != 0 {
		t.Fatalf("an unconditional update reached the barrier: %+v", r.Pending)
	}
}

// An update sent through v1 of a custom resource is held; the API then stops serving v2. A
// read through v2 answers 404 although the object is there and the update can still be
// stored through v1. The writer reads through the version the attempt used, so it finds the
// object at the update's precondition and keeps the attempt pending.
func TestNotFoundThroughAnotherVersionIsNotAbsence(t *testing.T) {
	env := environment(t, "version")
	ctx := context.Background()
	w := writer(t, env)
	w.Audit = nil
	widget := func(version string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(widgetGroup() + "/" + version)
		u.SetKind("Widget")
		u.SetNamespace(env)
		u.SetName("widget")
		return u
	}
	obj := widget("v1")
	if _, err := w.Create(ctx, obj); err != nil {
		t.Fatal(err)
	}
	// The operator's mapper knows both versions, v2 the preferred one.
	if _, err := w.Client.RESTMapper().RESTMapping(obj.GroupVersionKind().GroupKind()); err != nil {
		t.Fatal(err)
	}
	obj.Object["spec"] = map[string]any{"step": "late"}
	h := heldWrite(t, env, "widget", loseAnswer, func() (string, error) { return w.Update(ctx, obj) })
	a, release, done := h.Attempt, h.release, h.done
	if a.Version != "v1" {
		t.Fatalf("the attempt recorded version %q, the update was sent through v1", a.Version)
	}
	setServed(t, "v2", false)
	t.Cleanup(func() { setServed(t, "v2", true) })
	waitFor(t, "v2 to leave the API", func() bool {
		err := admin.Get(ctx, client.ObjectKeyFromObject(obj), widget("v2"))
		return apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
	})
	stillPending(t, w, a)
	notDeletable(t, env, a)
	endAndDelete(t, w, release, done)
}

// The listing that looks for an updated widget goes to widgets. A controller-runtime client
// that made up the list kind from the object's kind, WidgetList, would find it in the
// mappings it keeps by kind: once the client has read a WidgetList, that kind means
// widgetlists, another resource. The listing would find nothing there and take the widget
// for gone while its update is still held.
func TestListingReadsTheResourceOfTheAttempt(t *testing.T) {
	env := environment(t, "listing")
	ctx := context.Background()
	w := writer(t, env)
	w.Audit = nil
	other := &unstructured.Unstructured{}
	other.SetAPIVersion(widgetGroup() + "/v1")
	other.SetKind("WidgetList")
	if err := w.Client.Get(ctx, client.ObjectKey{Namespace: env, Name: "listed"}, other); !apierrors.IsNotFound(err) {
		t.Fatalf("read of a WidgetList: %v", err)
	}
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(widgetGroup() + "/v1")
	obj.SetKind("Widget")
	obj.SetNamespace(env)
	obj.SetName("listed")
	if _, err := w.Create(ctx, obj); err != nil {
		t.Fatal(err)
	}
	obj.Object["spec"] = map[string]any{"step": "late"}
	h := heldWrite(t, env, "listed", loseAnswer, func() (string, error) { return w.Update(ctx, obj) })
	stillPending(t, w, h.Attempt)
	notDeletable(t, env, h.Attempt)
	endAndDelete(t, w, h.release, h.done)
}

func setServed(t *testing.T, version string, served bool) {
	t.Helper()
	ctx := context.Background()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := admin.Get(ctx, client.ObjectKey{Name: "widgets." + widgetGroup()}, crd); err != nil {
		t.Fatal(err)
	}
	for i := range crd.Spec.Versions {
		if crd.Spec.Versions[i].Name == version {
			crd.Spec.Versions[i].Served = served
		}
	}
	if err := admin.Update(ctx, crd); err != nil {
		t.Fatal(err)
	}
}

// An attempt whose answer was lost and whose object is gone, deleted while the barrier did
// not see the DELETE, before any read ends only on the audit log's record of its request:
// never before the audit log has it.
func TestLostAnswerEndsOnTheAuditLog(t *testing.T) {
	env := environment(t, "audit")
	w := writer(t, env)
	h := lateCreate(t, w, "audited", loseAnswer)
	a, release, done := h.Attempt, h.release, h.done
	release()
	wait(t, "the end of the held CREATE", done)
	// The barrier does not see this DELETE: the deletions webhook ignores its failures.
	blind.Store(env, true)
	if err := admin.Delete(context.Background(), configMap(env, "audited")); err != nil {
		t.Fatal(err)
	}
	w.Audit = nil // the audit log is not available yet
	stillPending(t, w, a)
	w.Audit = auditLog()
	open, err := w.ResolvePending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("the audit log did not end the CREATE: %+v", open)
	}
}

// The attempt is what the request's field manager names, never what the object's annotations
// say: a mutating webhook may rewrite the object before the barrier sees it.
func TestAttemptIdentityComesFromTheRequest(t *testing.T) {
	env := environment(t, "identity")
	ctx := context.Background()
	op := operatorClient(t)
	cm := configMap(env, "unbound")
	cm.Annotations = map[string]string{"runtime.getloopscale.com/attempt": "someone-else"}
	err := op.Create(barrier.WithAuditID(ctx, "unbound"), cm, client.FieldOwner("loop-runtime-operator"))
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "field manager") {
		t.Fatalf("a write of the operator without its attempt in the field manager: %v", err)
	}
	w := writer(t, env)
	id, err := w.Create(ctx, configMap(env, "bound"))
	if err != nil {
		t.Fatal(err)
	}
	events, err := auditLog().Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	named := false
	for _, ev := range events {
		named = named || (ev.Stage == barrier.StageResponseComplete && ev.Annotations[barrier.AuditAnnotation] == id)
	}
	if !named {
		t.Fatalf("the audit event of attempt %s does not name it: %+v", id, events)
	}
}
