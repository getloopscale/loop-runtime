// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/apply"
)

// platformObjects creates what the platform's own controllers put in a namespace before a
// release (the secret sync's SecretStore and ExternalSecret, an Issuer): the matrix gives
// them to those controllers, and the operator never writes them.
func platformObjects(t *testing.T, e *env) {
	t.Helper()
	for _, u := range []*unstructured.Unstructured{
		object(gvkSecretStore, e.ns, "store", map[string]any{
			"provider": map[string]any{"fake": map[string]any{"data": []any{
				map[string]any{"key": "/web/token", "value": "not-a-secret", "version": "v1"},
			}}},
		}),
		object(gvkExternalSecret, e.ns, "web-env", map[string]any{
			"refreshInterval": "1h",
			"secretStoreRef":  map[string]any{"name": "store", "kind": "SecretStore"},
			"target":          map[string]any{"name": "web-env", "creationPolicy": "Owner"},
			"data": []any{map[string]any{
				"secretKey": "TOKEN",
				"remoteRef": map[string]any{"key": "/web/token", "version": "v1"},
			}},
		}),
		object(gvkIssuer, e.ns, "self", map[string]any{"selfSigned": map[string]any{}}),
	} {
		if err := e.raw.Create(context.Background(), u); err != nil {
			t.Fatalf("platform object %s: %v", u.GetName(), err)
		}
	}
}

func certificate(ns string) apply.Desired {
	return apply.Desired{Object: object(gvkCertificate, ns, "web-tls", map[string]any{
		"secretName": "web-tls",
		"dnsNames":   []any{host(ns)},
		"issuerRef":  map[string]any{"name": "self", "kind": "Issuer"},
	})}
}

func conditionTrue(u *unstructured.Unstructured, kind string) bool {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if ok && m["type"] == kind && m["status"] == "True" {
			return true
		}
	}
	return false
}

// TestUnchangedApplyWritesNothing: once the cell matches the release, applying the same
// release again sends no write (journal included), even after Argo Rollouts, External
// Secrets and cert-manager wrote status, annotations and derived objects of their own.
func TestUnchangedApplyWritesNothing(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "apply-unchanged")
	platformObjects(t, e)
	desired := append([]apply.Desired{certificate(e.ns)}, server{ns: e.ns, text: "v1", replicas: 2}.desired()...)
	desired = append(desired, worker(e.ns, "jobs", "worker"))
	if err := e.applyAll(ctx, desired); err != nil {
		t.Fatal(err)
	}
	waitHealthy(t, e.raw, e.ns)
	// The resourceVersions below are compared across the unchanged applies, so every
	// controller must be done with what it writes: the worker's Deployment controller too.
	waitSettled(t, e.raw, e.ns, "jobs", 1)
	waitFor(t, 3*time.Minute, "ExternalSecret and Certificate ready", func() (bool, error) {
		es := get(t, e.raw, gvkExternalSecret, e.ns, "web-env")
		cert := get(t, e.raw, gvkCertificate, e.ns, "web-tls")
		return conditionTrue(es, "Ready") && conditionTrue(cert, "Ready"), nil
	})

	before := map[string]string{}
	for _, d := range desired {
		live := get(t, e.raw, d.Object.GroupVersionKind(), e.ns, d.Object.GetName())
		before[d.Object.GetKind()+"/"+d.Object.GetName()] = live.GetResourceVersion()
	}
	e.restart(1, 0, false)
	for round := 0; round < 3; round++ {
		if err := e.applyAll(ctx, desired); err != nil {
			t.Fatal(err)
		}
	}
	if w := e.writer.Writes(); w != 0 {
		t.Errorf("three applies of an unchanged release sent %d writes, want 0: %v", w, e.writer.Written())
	}
	for _, d := range desired {
		k := d.Object.GetKind() + "/" + d.Object.GetName()
		if rv := get(t, e.raw, d.Object.GroupVersionKind(), e.ns, d.Object.GetName()).GetResourceVersion(); rv != before[k] {
			t.Errorf("%s moved from resourceVersion %s to %s", k, before[k], rv)
		}
	}
	t.Logf("children: %d, writes over three unchanged applies: %d", len(desired), e.writer.Writes())
}

// TestDeleteHonorsTheIdentityThatWasRead: a DELETE carries the UID and resourceVersion that
// were read, so it never removes an object that changed or was replaced since.
func TestDeleteHonorsTheIdentityThatWasRead(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "apply-delete")
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "target", "a")); err != nil {
		t.Fatal(err)
	}
	read := apply.RefOf(get(t, e.raw, gvkMiddleware, e.ns, "target"))

	// Someone changes it after the read.
	changed := get(t, e.raw, gvkMiddleware, e.ns, "target")
	if err := unstructured.SetNestedField(changed.Object, "b", "spec", "headers", "customRequestHeaders", "X-Release"); err != nil {
		t.Fatal(err)
	}
	if err := e.raw.Update(ctx, changed); err != nil {
		t.Fatal(err)
	}
	var pre *apply.PreconditionError
	if err := e.applier.Delete(ctx, read, metav1.DeletePropagationBackground); !errors.As(err, &pre) {
		t.Fatalf("delete on a stale resourceVersion: err = %v, want a precondition failure", err)
	}
	get(t, e.raw, gvkMiddleware, e.ns, "target")

	// A different object under the same name.
	stale := apply.RefOf(get(t, e.raw, gvkMiddleware, e.ns, "target"))
	if err := e.raw.Delete(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "target", "c")); err != nil {
		t.Fatal(err)
	}
	if err := e.applier.Delete(ctx, stale, metav1.DeletePropagationBackground); !errors.As(err, &pre) {
		t.Fatalf("delete with the UID of a replaced object: err = %v, want a precondition failure", err)
	}
	replacement := get(t, e.raw, gvkMiddleware, e.ns, "target")
	if replacement.GetUID() == stale.UID {
		t.Fatal("the replacement has the old UID")
	}

	if err := e.applier.Delete(ctx, apply.RefOf(replacement), metav1.DeletePropagationBackground); err != nil {
		t.Fatalf("delete with the identity just read: %v", err)
	}
	waitFor(t, time.Minute, "the Middleware to be gone", func() (bool, error) {
		err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "target"}, object(gvkMiddleware, e.ns, "target", nil))
		return apierrors.IsNotFound(err), err
	})
	if open := e.drain(t); len(open) != 0 {
		t.Errorf("operations left open: %v", open)
	}
}

// audit lists every object of the audited kinds in the namespace, with no label selector,
// and returns, as Kind/name, the ones that carry a mark of the owner (its label or the
// annotation of one of its operations) and are not being deleted, with the ones that are.
func audit(t *testing.T, e *env) (live, terminating []string) {
	t.Helper()
	for _, kind := range auditedKinds {
		items, served := listKind(t, e.raw, e.ns, kind)
		if !served {
			t.Logf("audit: %s is not served by this cluster, so no object of it exists", kind)
		}
		for _, item := range items {
			_, annotated := item.GetAnnotations()[apply.AnnotationOperation]
			if item.GetLabels()[apply.LabelOwnerUID] != ownerUID && !annotated {
				continue
			}
			if metav1.GetControllerOfNoCopy(&item) != nil {
				continue // derived: its controller owns it
			}
			name := kind.Kind + "/" + item.GetName()
			if item.GetDeletionTimestamp() != nil {
				terminating = append(terminating, name)
			} else {
				live = append(live, name)
			}
		}
	}
	sort.Strings(live)
	sort.Strings(terminating)
	return live, terminating
}

func desiredNames(desired []apply.Desired) []string {
	var out []string
	for _, d := range desired {
		out = append(out, d.Object.GetKind()+"/"+d.Object.GetName())
	}
	sort.Strings(out)
	return out
}

// checkConverged checks the cell holds exactly the desired set: every desired object exists
// under a UID the journal confirmed for the owner, written by this revision, with the
// declared content; nothing else of the owner lives in the namespace.
func checkConverged(t *testing.T, e *env, desired []apply.Desired, revision int64, label string) {
	t.Helper()
	inv, err := e.applier.Journal.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range desired {
		live := get(t, e.raw, d.Object.GroupVersionKind(), e.ns, d.Object.GetName())
		name := d.Object.GetKind() + "/" + d.Object.GetName()
		if live.GetLabels()[apply.LabelRevision] != fmt.Sprint(revision) {
			t.Errorf("%s: %s holds revision %s, want %d", label, name, live.GetLabels()[apply.LabelRevision], revision)
		}
		if rec, ok := inv[live.GetUID()]; !ok || rec.OwnerUID != ownerUID || rec.Name != live.GetName() {
			t.Errorf("%s: %s (UID %s) has no confirmed identity in the journal (%+v)", label, name, live.GetUID(), rec)
		}
		for _, path := range [][]string{{"spec", "headers"}, {"spec", "template", "spec", "containers"}} {
			want, wok, _ := unstructured.NestedFieldNoCopy(d.Object.Object, path...)
			got, gok, _ := unstructured.NestedFieldNoCopy(live.Object, path...)
			if wok && (!gok || !declaredIn(want, got)) {
				t.Errorf("%s: %s %s is %v, want %v", label, name, strings.Join(path, "."), got, want)
			}
		}
	}
	live, terminating := audit(t, e)
	if want := desiredNames(desired); fmt.Sprint(live) != fmt.Sprint(want) {
		t.Errorf("%s: the namespace holds %v of the owner, want %v (being deleted: %v)", label, live, want, terminating)
	}
}

// declaredIn reports whether every field declared in want has the same value in got; the API
// server adds defaults to got.
func declaredIn(want, got any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range w {
			if !declaredIn(v, g[k]) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !declaredIn(w[i], g[i]) {
				return false
			}
		}
		return true
	default:
		return fmt.Sprint(want) == fmt.Sprint(got)
	}
}

// namespaceState is an independent reading of the namespace: every object of the audited
// kinds, with no selector, traced through controller references to the object at its root.
type namespaceState struct {
	// roots counts, per root (Kind/name), the objects under it, the root included.
	roots map[string]int
	// terminating names the objects being deleted. dangling and foreign name, among the
	// others, the objects whose controller is gone and the ones whose root is outside the
	// release: orphans, unless the garbage collector is about to act on them.
	terminating, dangling, foreign []string
}

func readNamespace(t *testing.T, e *env, desired []apply.Desired) namespaceState {
	t.Helper()
	want := map[string]bool{}
	for root := range platformRoots {
		want[root] = true
	}
	for _, d := range desired {
		want[d.Object.GetKind()+"/"+d.Object.GetName()] = true
	}
	byUID := map[types.UID]*unstructured.Unstructured{}
	var all []*unstructured.Unstructured
	for _, kind := range auditedKinds {
		items, _ := listKind(t, e.raw, e.ns, kind)
		for i := range items {
			item := &items[i]
			byUID[item.GetUID()] = item
			all = append(all, item)
		}
	}
	st := namespaceState{roots: map[string]int{}}
	for _, item := range all {
		name := item.GetKind() + "/" + item.GetName()
		if item.GetDeletionTimestamp() != nil {
			st.terminating = append(st.terminating, name)
			continue
		}
		root := item
		for {
			ctrl := metav1.GetControllerOfNoCopy(root)
			if ctrl == nil {
				break
			}
			parent, ok := byUID[ctrl.UID]
			if !ok {
				st.dangling = append(st.dangling, name+" (controller "+ctrl.Kind+"/"+ctrl.Name+" gone)")
				root = nil
				break
			}
			root = parent
		}
		if root == nil {
			continue
		}
		rootName := root.GetKind() + "/" + root.GetName()
		// cert-manager writes the Secret of a Certificate without an owner reference unless
		// told to: its root is the Certificate it names.
		if cert := root.GetAnnotations()["cert-manager.io/certificate-name"]; root.GetKind() == "Secret" && cert != "" {
			rootName = "Certificate/" + cert
		}
		st.roots[rootName]++
		if !want[rootName] {
			st.foreign = append(st.foreign, name+" under "+rootName)
		}
	}
	sort.Strings(st.terminating)
	sort.Strings(st.dangling)
	sort.Strings(st.foreign)
	return st
}

// waitNamespaceMatches waits, on repeated independent readings, until every object that is
// not being deleted keeps its controller and traces back to the release (the garbage
// collector gets to act on what a deletion left behind); then it checks the release's own
// objects as checkConverged does. Objects being deleted may remain between rounds; the
// final reading of the test requires them gone.
func waitNamespaceMatches(t *testing.T, e *env, desired []apply.Desired, revision int64, label string) {
	t.Helper()
	waitFor(t, 2*time.Minute, label+": the namespace to match the release", func() (bool, error) {
		st := readNamespace(t, e, desired)
		return len(st.dangling) == 0 && len(st.foreign) == 0, fmt.Errorf("dangling %v, outside the release %v", st.dangling, st.foreign)
	})
	checkConverged(t, e, desired, revision, label)
}

// TestInterruptedApplyConvergesWithoutOrphans: a real release change (the server's pods move
// from v1 to v2, a worker is replaced, a Middleware changes) is interrupted at every write of
// a clean change, the journal's included, each named by what it writes, once before the
// write is sent and once after the API server accepted it with the answer lost. A point the
// run does not reach is run again, and fails the test if it never is. A new operator process
// on the same journal converges; an independent reading of the namespace then finds nothing
// being deleted, nothing without its controller (derived objects included) and nothing outside
// the release. The only operations left open are the CREATEs the fault kept from being sent,
// and none is closed by hand. The server answers every request throughout.
func TestInterruptedApplyConvergesWithoutOrphans(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "apply-interrupted")
	release := func(text, job, setting string) []apply.Desired {
		s := server{ns: e.ns, text: text, replicas: 2}
		return append(s.desired(), worker(e.ns, job, job), middleware(e.ns, "settings", setting))
	}
	v1, v2 := release("v1", "jobs-a", "one"), release("v2", "jobs-b", "two")

	revision := int64(1)
	if err := e.applyAll(ctx, v1); err != nil {
		t.Fatal(err)
	}
	waitHealthy(t, e.raw, e.ns)
	tr := startTraffic(t, host(e.ns))
	waitServing(t, tr, "v1")

	// The writes of one clean change, v1 to v2, named.
	revision++
	e.restart(revision, 0, false)
	if err := e.applyAll(ctx, v2); err != nil {
		t.Fatal(err)
	}
	points := e.writer.Points()
	if len(points) == 0 {
		t.Fatal("the change from v1 to v2 sent no write")
	}
	t.Logf("a clean change from v1 to v2 takes %d writes: %v", len(points), points)
	waitNamespaceMatches(t, e, v2, revision, "clean change")
	base, _ := tr.failuresSince()

	unsent := map[string]bool{}
	runs := 0
	for _, lose := range []bool{false, true} {
		for _, p := range points {
			label := fmt.Sprintf("%s (lost answer %v)", p, lose)
			reached := false
			for try := 1; try <= 3 && !reached; try++ {
				// Back to v1, then v2 with the operator dying at p.
				revision++
				e.restart(revision, 0, false)
				if err := e.applyAll(ctx, v1); err != nil {
					t.Fatalf("%s: back to v1: %v", label, err)
				}
				waitNamespaceMatches(t, e, v1, revision, label+": back to v1")
				revision++
				e.restartOn(revision, p, lose)
				err := e.applyAll(ctx, v2)
				injected, sent := e.writer.Injected()
				if injected == "" {
					// This run took another path (an object a controller had not touched yet
					// needed no ownership release): the point is run again.
					if err != nil {
						t.Fatalf("%s: %v", label, err)
					}
					t.Logf("%s: not reached on try %d", label, try)
					continue
				}
				reached = true
				if !errors.Is(err, errCrash) {
					t.Fatalf("%s: err = %v, want the injected crash", label, err)
				}
				e.restart(revision, 0, false)
				if err := e.applyAll(ctx, v2); err != nil {
					t.Fatalf("%s: the next process did not converge: %v", label, err)
				}
				waitNamespaceMatches(t, e, v2, revision, label)
				for _, o := range e.drain(t) {
					if unsent[o.ID] {
						continue
					}
					if !neverSent(o, injected, sent) {
						t.Errorf("%s: operation left open: %s", label, o)
						continue
					}
					unsent[o.ID] = true
					t.Logf("%s: open, as it must stay: %s", label, o)
				}
				runs++
			}
			if !reached {
				t.Errorf("%s: never reached in 3 runs", label)
			}
		}
	}

	// The final reading, independent of what the operator recorded: once the deletions the
	// rounds started have finished, nothing is left over.
	var st namespaceState
	waitFor(t, 3*time.Minute, "the deletions to finish", func() (bool, error) {
		st = readNamespace(t, e, v2)
		ok := len(st.terminating) == 0 && len(st.dangling) == 0 && len(st.foreign) == 0
		return ok, fmt.Errorf("terminating %v, dangling %v, outside the release %v", st.terminating, st.dangling, st.foreign)
	})
	for _, d := range v2 {
		if st.roots[d.Object.GetKind()+"/"+d.Object.GetName()] == 0 {
			t.Errorf("final reading: %s/%s is missing", d.Object.GetKind(), d.Object.GetName())
		}
	}
	pending, err := e.applier.Journal.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range pending {
		if !unsent[o.ID] {
			t.Errorf("final reading: the journal holds %s %s %s, which is not an operation the fault kept from being sent", o.Kind, o.Ref, o.ID)
		}
	}
	all, first := tr.failuresSince()
	if all != base {
		t.Errorf("%d requests failed while the operator died %d times; first: %s", all-base, runs, first)
	}
	w := tr.snapshot()
	for text := range w.answers {
		if text != "v1" && text != "v2" {
			t.Errorf("the server answered %q", text)
		}
	}
	t.Logf("interruptions: %d over %d named writes, before and after the answer; operations never sent, left open: %d; requests: %d, failed: %d; objects per root: %v",
		runs, len(points), len(unsent), w.total(), all-base, st.roots)
}

// faultyAudit plays an audit source that is late, down or loses events, over the real one.
type faultyAudit struct {
	inner apply.AuditLog
	mode  string // "late", "down", "lossy" or "" for the real source
	calls int
}

func (f *faultyAudit) Events(ctx context.Context, id string) ([]apply.AuditEvent, error) {
	f.calls++
	switch f.mode {
	case "late", "lossy":
		return nil, nil
	case "down":
		return nil, errors.New("audit source unavailable (injected)")
	}
	return f.inner.Events(ctx, id)
}

// TestCleanupWaitsForAHeldCreateAndRemovesWhatItStored: a CREATE the API server admitted and
// holds (a validating webhook) while its writer dies. The generation closes; no new CREATE
// is admitted, and absence stays unconfirmed while the held one has no evidence of its end.
// Released, it stores the object, which the cleanup then finds and deletes.
func TestCleanupWaitsForAHeldCreateAndRemovesWhatItStored(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "cleanup-held")
	hold := startHoldingWebhook(t, e.ns)

	// Write 1 is the journal's Begin, write 2 the CREATE: its answer is lost, and the
	// process that sent it never completes the operation.
	e.restart(1, 2, true)
	created := make(chan error, 1)
	go func() {
		_, err := e.applier.Apply(ctx, middleware(e.ns, "held-settings", "x"))
		created <- err
	}()
	hold.waitHeld(t)

	tenant := &apply.ConfigMapJournal{Client: e.raw, Reader: e.raw, Namespace: platformNamespace, Name: e.journal}
	if err := tenant.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	e.restart(1, 0, false)
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "late", "y")); !errors.Is(err, apply.ErrGenerationClosed) {
		t.Fatalf("a CREATE after the close: err = %v, want ErrGenerationClosed", err)
	}
	for i := 0; i < 3; i++ {
		e.restart(1, 0, false)
		absent, _, err := e.applier.ConfirmAbsence(ctx, e.ns)
		if absent || !errors.Is(err, apply.ErrIndeterminate) {
			t.Fatalf("absence while a CREATE is held (try %d): absent=%v err=%v, want indeterminate", i+1, absent, err)
		}
		t.Logf("held, try %d: %v", i+1, err)
	}

	hold.release()
	if err := <-created; !errors.Is(err, errCrash) {
		t.Fatalf("the held CREATE: err = %v, want the lost answer", err)
	}
	stored := get(t, e.raw, gvkMiddleware, e.ns, "held-settings")
	e.restart(1, 0, false)
	absent, residues, err := e.applier.ConfirmAbsence(ctx, e.ns)
	if err != nil || absent || len(residues) != 1 || residues[0].Ref.UID != stored.GetUID() {
		t.Fatalf("after the CREATE stored: absent=%v residues=%v err=%v, want the stored object", absent, residues, err)
	}
	if _, err := e.applier.Prune(ctx, e.ns, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "absence confirmed", func() (bool, error) {
		absent, residues, err := e.applier.ConfirmAbsence(ctx, e.ns)
		return absent, fmt.Errorf("residues %v, err %v", residues, err)
	})
}

// TestCreateWhoseObjectVanishedEndsOnlyOnAuditEvidence: a CREATE is stored, its answer lost,
// and the object deleted by someone else before any recovery reads it. Only the audit log
// can end the operation now. While the source is late, down or has lost the event, absence
// stays unconfirmed across process restarts, with a diagnostic naming the operation; once
// the source delivers the 201, absence is confirmed.
func TestCreateWhoseObjectVanishedEndsOnlyOnAuditEvidence(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "cleanup-vanished")
	e.restart(1, 2, true)
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "vanishing", "x")); !errors.Is(err, errCrash) {
		t.Fatalf("err = %v, want the lost answer", err)
	}
	pending, err := e.applier.Journal.Pending(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %v (err %v), want the CREATE", pending, err)
	}
	id := pending[0].ID
	if err := e.raw.Delete(ctx, get(t, e.raw, gvkMiddleware, e.ns, "vanishing")); err != nil {
		t.Fatal(err)
	}
	tenant := &apply.ConfigMapJournal{Client: e.raw, Reader: e.raw, Namespace: platformNamespace, Name: e.journal}
	if err := tenant.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}

	source := &faultyAudit{inner: auditLog{}}
	e.audit = source
	for _, mode := range []string{"late", "down", "lossy", "late"} {
		source.mode = mode
		for i := 0; i < 2; i++ {
			e.restart(1, 0, false)
			absent, _, err := e.applier.ConfirmAbsence(ctx, e.ns)
			if absent {
				t.Fatalf("absence confirmed with the audit source %s", mode)
			}
			if mode == "down" && (err == nil || errors.Is(err, apply.ErrIndeterminate)) {
				t.Fatalf("audit source down: err = %v, want the source's error", err)
			}
			if mode != "down" && (!errors.Is(err, apply.ErrIndeterminate) || !strings.Contains(err.Error(), id)) {
				t.Fatalf("audit source %s: err = %v, want indeterminate naming %s", mode, err, id)
			}
			t.Logf("source %s, process %d: %v", mode, i+1, err)
		}
	}
	source.mode = ""
	e.restart(1, 0, false)
	absent, residues, err := e.applier.ConfirmAbsence(ctx, e.ns)
	if err != nil || !absent {
		t.Fatalf("with the audit event delivered: absent=%v residues=%v err=%v, want absence confirmed", absent, residues, err)
	}
	t.Logf("the audit source was asked %d times before it delivered", source.calls)
}

// TestPruneLeavesWhatItCannotProveItCreated: an object recreated by someone else under the
// same name, with the owner's label and the old operation annotation copied, and an object a
// newer revision wrote, are both left in place by a prune that no longer wants them.
func TestPruneLeavesWhatItCannotProveItCreated(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "prune-foreign")
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "copied", "a")); err != nil {
		t.Fatal(err)
	}
	original := get(t, e.raw, gvkMiddleware, e.ns, "copied")
	if err := e.raw.Delete(ctx, original); err != nil {
		t.Fatal(err)
	}
	clone := object(gvkMiddleware, e.ns, "copied", map[string]any{"headers": map[string]any{}})
	clone.SetLabels(original.GetLabels())
	clone.SetAnnotations(original.GetAnnotations())
	if err := e.raw.Create(ctx, clone); err != nil {
		t.Fatal(err)
	}

	e.restart(2, 0, false)
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "newer", "b")); err != nil {
		t.Fatal(err)
	}

	e.restart(1, 0, false)
	residues, err := e.applier.Prune(ctx, e.ns, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"copied", "newer"} {
		get(t, e.raw, gvkMiddleware, e.ns, name)
	}
	var got []string
	for _, r := range residues {
		got = append(got, r.Ref.Name)
		t.Logf("left: %s", r)
	}
	sort.Strings(got)
	if fmt.Sprint(got) != "[copied newer]" {
		t.Errorf("residues %v, want the clone and the newer revision's object", got)
	}
}

// TestDelayedApplyNeverBringsBackADeletedObject: an apply is journaled, then its process
// stalls before the request leaves. The object is deleted and the generation closed; the
// absence is confirmed. When the stalled request is finally sent, the API server must refuse
// it (it names the UID it read), and the object stays gone (codex review of #1074, B9).
func TestDelayedApplyNeverBringsBackADeletedObject(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "late-apply")
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "late", "a")); err != nil {
		t.Fatal(err)
	}
	e.restart(2, 0, false)
	stalled := e.applier
	held, release := e.writer.holdWrite("apply Middleware/late")
	done := make(chan error, 1)
	go func() {
		_, err := stalled.Apply(ctx, middleware(e.ns, "late", "b"))
		done <- err
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("the apply finished without being held: %v", err)
	}

	if err := e.raw.Delete(ctx, get(t, e.raw, gvkMiddleware, e.ns, "late")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the Middleware to be gone", func() (bool, error) {
		err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "late"}, object(gvkMiddleware, e.ns, "late", nil))
		return apierrors.IsNotFound(err), err
	})
	tenant := &apply.ConfigMapJournal{Client: e.raw, Reader: e.raw, Namespace: platformNamespace, Name: e.journal}
	if err := tenant.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	e.restart(2, 0, false)
	absent, residues, err := e.applier.ConfirmAbsence(ctx, e.ns)
	t.Logf("before the stalled apply is sent: absent=%v residues=%v err=%v", absent, residues, err)

	close(release)
	err = <-done
	if err == nil {
		t.Fatal("the delayed apply succeeded on a deleted object")
	}
	t.Logf("the delayed apply: %v", err)
	getErr := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "late"}, object(gvkMiddleware, e.ns, "late", nil))
	if !apierrors.IsNotFound(getErr) {
		t.Fatalf("the delayed apply brought the object back (get: %v)", getErr)
	}
	absent, residues, err = e.applier.ConfirmAbsence(ctx, e.ns)
	if err != nil || !absent {
		t.Fatalf("after the delayed apply: absent=%v residues=%v err=%v, want absence confirmed", absent, residues, err)
	}
}

// TestRecoveredCreateNeverAdoptsAClone: a CREATE is stored and its answer lost. Before any
// process reads it back, the object is deleted and another one takes the name with the
// owner's label and the operation annotation copied. The recovery must not record the
// clone as the object the CREATE stored: the clone is neither adopted by an apply nor
// deleted by a prune (codex review of #1074).
func TestRecoveredCreateNeverAdoptsAClone(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "create-clone")
	// Write 1 is the journal's Begin, write 2 the CREATE, whose answer is lost.
	e.restart(1, 2, true)
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "copied", "a")); !errors.Is(err, errCrash) {
		t.Fatalf("err = %v, want the lost answer", err)
	}
	original := get(t, e.raw, gvkMiddleware, e.ns, "copied")
	if err := e.raw.Delete(ctx, original); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the original to be gone", func() (bool, error) {
		err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "copied"}, object(gvkMiddleware, e.ns, "copied", nil))
		return apierrors.IsNotFound(err), err
	})
	clone := object(gvkMiddleware, e.ns, "copied", map[string]any{"headers": map[string]any{}})
	clone.SetLabels(original.GetLabels())
	clone.SetAnnotations(original.GetAnnotations())
	if err := e.raw.Create(ctx, clone); err != nil {
		t.Fatal(err)
	}

	e.restart(1, 0, false)
	if _, err := e.applier.Resolve(ctx); err != nil {
		t.Fatal(err)
	}
	inv, err := e.applier.Journal.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := inv[clone.GetUID()]; ok {
		t.Fatalf("the recovery recorded the clone %s as the object the CREATE stored", clone.GetUID())
	}
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "copied", "b")); !errors.Is(err, apply.ErrForeignObject) {
		t.Errorf("apply on the clone: err = %v, want ErrForeignObject", err)
	}
	if _, err := e.applier.Prune(ctx, e.ns, nil); err != nil {
		t.Fatal(err)
	}
	if live := get(t, e.raw, gvkMiddleware, e.ns, "copied"); live.GetUID() != clone.GetUID() {
		t.Fatalf("the clone was replaced by %s", live.GetUID())
	}
	if spec, _, _ := unstructured.NestedMap(get(t, e.raw, gvkMiddleware, e.ns, "copied").Object, "spec"); fmt.Sprint(spec) != fmt.Sprint(clone.Object["spec"]) {
		t.Errorf("the clone was written: spec %v", spec)
	}
}

// TestDeleteAndProtectionNeverOverlap: a DELETE and a protection of the same object, in both
// orders, with the DELETE held after its Begin was stored (codex, third review of #1074).
// DELETE first: the protection is refused while the DELETE is in flight, and the object goes.
// Protection first: the DELETE is refused at Begin, and the object stays.
func TestDeleteAndProtectionNeverOverlap(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "protect-order")
	controller := &apply.ConfigMapJournal{Client: e.raw, Reader: e.raw, Namespace: platformNamespace, Name: e.journal}
	if err := e.applyAll(ctx, []apply.Desired{middleware(e.ns, "victim", "a")}); err != nil {
		t.Fatal(err)
	}

	// DELETE first, held after its Begin.
	e.restart(2, 0, false)
	victim := get(t, e.raw, gvkMiddleware, e.ns, "victim")
	held, release := e.writer.holdWrite("delete Middleware/victim")
	done := make(chan error, 1)
	go func() {
		_, err := e.applier.Prune(ctx, e.ns, nil)
		done <- err
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("the prune finished without sending the DELETE: %v", err)
	}
	err := controller.Serve(ctx, 1, 2, apply.ProtectServed, []types.UID{victim.GetUID()})
	close(release)
	if perr := <-done; perr != nil {
		t.Fatalf("the held prune: %v", perr)
	}
	if !errors.Is(err, apply.ErrDeletePending) {
		t.Fatalf("protection while the DELETE was in flight: err = %v, want ErrDeletePending", err)
	}
	waitFor(t, time.Minute, "the Middleware to be gone", func() (bool, error) {
		err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "victim"}, object(gvkMiddleware, e.ns, "victim", nil))
		return apierrors.IsNotFound(err), err
	})

	// Protection first: the DELETE is refused when it begins.
	e.restart(3, 0, false)
	if err := e.applyAll(ctx, []apply.Desired{middleware(e.ns, "victim", "b")}); err != nil {
		t.Fatal(err)
	}
	victim = get(t, e.raw, gvkMiddleware, e.ns, "victim")
	if err := controller.Serve(ctx, 1, 3, apply.ProtectActive, []types.UID{victim.GetUID()}); err != nil {
		t.Fatal(err)
	}
	e.restart(3, 0, false)
	err = e.applier.Delete(ctx, apply.RefOf(victim), metav1.DeletePropagationBackground)
	if !errors.Is(err, apply.ErrProtected) {
		t.Fatalf("DELETE of a protected object: err = %v, want ErrProtected", err)
	}
	if now := get(t, e.raw, gvkMiddleware, e.ns, "victim"); now.GetUID() != victim.GetUID() {
		t.Fatalf("the protected Middleware was replaced: UID %s, was %s", now.GetUID(), victim.GetUID())
	}
	residues, err := e.applier.Prune(ctx, e.ns, nil)
	if err != nil || len(residues) != 1 {
		t.Fatalf("prune of a protected object: residues %v err %v, want it left with its reason", residues, err)
	}
	t.Logf("left: %v", residues)
	for _, o := range e.drain(t) {
		t.Errorf("operation left open: %s", o)
	}
}

// TestIssuedSecretGoesAfterItsCertificate: cert-manager issues the Secret of a Certificate the
// operator applied. The issuance is bound to that Secret on the evidence cert-manager's own
// write leaves (its issuing field manager), kept while the Certificate lives, and the Secret
// is deleted by its bound UID once the Certificate is gone; absence is then confirmed.
func TestIssuedSecretGoesAfterItsCertificate(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "issued-secret")
	platformObjects(t, e)
	if err := e.applyAll(ctx, []apply.Desired{certificate(e.ns)}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Minute, "the Certificate to be ready", func() (bool, error) {
		return conditionTrue(get(t, e.raw, gvkCertificate, e.ns, "web-tls"), "Ready"), nil
	})
	secret := get(t, e.raw, schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, e.ns, "web-tls")
	var managers []string
	for _, m := range secret.GetManagedFields() {
		managers = append(managers, m.Manager+"/"+string(m.Operation))
	}
	t.Logf("managers of the issued Secret: %v", managers)

	if _, err := e.applier.Prune(ctx, e.ns, []apply.Desired{certificate(e.ns)}); err != nil {
		t.Fatal(err)
	}
	iss, err := e.applier.Journal.Issuances(ctx, e.ns)
	if err != nil || len(iss) != 1 || iss[0].SecretUID != secret.GetUID() {
		t.Fatalf("issuances %+v (err %v), want the Secret %s bound", iss, err, secret.GetUID())
	}

	waitFor(t, 2*time.Minute, "the Certificate and then its Secret to be gone", func() (bool, error) {
		residues, err := e.applier.Prune(ctx, e.ns, nil)
		if err != nil {
			return false, err
		}
		gone := apierrors.IsNotFound(e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "web-tls"}, object(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, e.ns, "web-tls", nil)))
		return gone, fmt.Errorf("residues %v", residues)
	})
	if err := (&apply.ConfigMapJournal{Client: e.raw, Reader: e.raw, Namespace: platformNamespace, Name: e.journal}).Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Minute, "absence to be confirmed", func() (bool, error) {
		absent, residues, err := e.applier.ConfirmAbsence(ctx, e.ns)
		return absent, fmt.Errorf("residues %v, err %v", residues, err)
	})
}

// TestCreateUnderTheEKSAuditPolicy: the API server logs with the audit policy EKS publishes,
// so a CREATE of a Middleware (a custom resource) is logged at Metadata, without the response
// body. With the create-uid webhook answering, the CREATE whose answer was lost is bound by
// the webhook's annotation to the UID it stored. With the webhook down, the audit event names
// no UID: the CREATE stays open, its diagnosis is kept in the journal and absence is not
// confirmed, until the object is gone and the name is free.
func TestCreateUnderTheEKSAuditPolicy(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "eks-audit")

	e.restartOn(1, writePoint{name: "create Middleware/annotated", occurrence: 1}, true)
	if _, err := e.applier.Apply(ctx, middleware(e.ns, "annotated", "a")); !errors.Is(err, errCrash) {
		t.Fatalf("err = %v, want the injected crash after the CREATE was sent", err)
	}
	e.restart(1, 0, false)
	if open, err := e.applier.Resolve(ctx); err != nil || len(open) != 0 {
		t.Fatalf("open %v err %v, want the CREATE bound by the webhook's annotation", open, err)
	}
	inv, err := e.applier.Journal.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	live := get(t, e.raw, gvkMiddleware, e.ns, "annotated")
	if rec, ok := inv[live.GetUID()]; !ok || rec.Name != "annotated" {
		t.Errorf("inventory %v, want the Middleware's UID %s recorded", inv, live.GetUID())
	}

	createUIDAnswers.Store(false)
	e.restartOn(1, writePoint{name: "create Middleware/unnamed", occurrence: 1}, true)
	_, err = e.applier.Apply(ctx, middleware(e.ns, "unnamed", "a"))
	createUIDAnswers.Store(true)
	if !errors.Is(err, errCrash) {
		t.Fatalf("err = %v, want the injected crash after the CREATE was sent", err)
	}
	e.restart(1, 0, false)
	var open []apply.OpenOperation
	waitFor(t, time.Minute, "the CREATE's audit event", func() (bool, error) {
		open, err = e.applier.Resolve(ctx)
		return err == nil && len(open) == 1 && strings.Contains(open[0].Missing, "indeterminate"), fmt.Errorf("open %v err %v", open, err)
	})
	diagnosis, ok, err := e.applier.Journal.Diagnosis(ctx, open[0].ID)
	if err != nil || !ok || !strings.Contains(diagnosis, "indeterminate") {
		t.Fatalf("diagnosis %q (kept %v, err %v), want the indeterminate identity kept", diagnosis, ok, err)
	}
	t.Logf("kept: %s", diagnosis)
	controller := &apply.ConfigMapJournal{Client: e.raw, Reader: e.raw, Namespace: platformNamespace, Name: e.journal}
	if err := controller.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if absent, _, err := e.applier.ConfirmAbsence(ctx, e.ns); absent || !errors.Is(err, apply.ErrIndeterminate) {
		t.Fatalf("absent=%v err=%v, want indeterminate while the CREATE's object may be the one named", absent, err)
	}

	for _, name := range []string{"annotated", "unnamed"} {
		if err := e.raw.Delete(ctx, get(t, e.raw, gvkMiddleware, e.ns, name)); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, time.Minute, "absence to be confirmed once the names are free", func() (bool, error) {
		absent, residues, err := e.applier.ConfirmAbsence(ctx, e.ns)
		return absent, fmt.Errorf("residues %v err %v", residues, err)
	})
}
