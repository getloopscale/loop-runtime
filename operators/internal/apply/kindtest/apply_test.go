// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/apply"
)

// supporting returns the children of the other controllers a cell runs: an ExternalSecret
// from a SecretStore (External Secrets' fake provider) and a Certificate from a self-signed
// Issuer (cert-manager). Both controllers write status and derived Secrets the operator
// never declares.
func supporting(ns string) []apply.Desired {
	return []apply.Desired{
		{Object: object(gvkSecretStore, ns, "store", map[string]any{
			"provider": map[string]any{"fake": map[string]any{"data": []any{
				map[string]any{"key": "/web/token", "value": "not-a-secret", "version": "v1"},
			}}},
		})},
		{Object: object(gvkExternalSecret, ns, "web-env", map[string]any{
			"refreshInterval": "1h",
			"secretStoreRef":  map[string]any{"name": "store", "kind": "SecretStore"},
			"target":          map[string]any{"name": "web-env", "creationPolicy": "Owner"},
			"data": []any{map[string]any{
				"secretKey": "TOKEN",
				"remoteRef": map[string]any{"key": "/web/token", "version": "v1"},
			}},
		})},
		{Object: object(gvkIssuer, ns, "self", map[string]any{"selfSigned": map[string]any{}})},
		{Object: object(gvkCertificate, ns, "web-tls", map[string]any{
			"secretName": "web-tls",
			"dnsNames":   []any{host(ns)},
			"issuerRef":  map[string]any{"name": "self", "kind": "Issuer"},
		})},
	}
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
// release again sends no write, even after Argo Rollouts, External Secrets and cert-manager
// wrote status, annotations and derived objects of their own.
func TestUnchangedApplyWritesNothing(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "apply-unchanged")
	desired := append(supporting(e.ns), server{ns: e.ns, text: "v1", replicas: 2}.desired()...)
	desired = append(desired, worker(e.ns, "jobs", "worker"))
	if err := e.applyAll(ctx, desired); err != nil {
		t.Fatal(err)
	}
	waitHealthy(t, e.raw, e.ns)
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
		t.Errorf("three applies of an unchanged release sent %d writes, want 0", w)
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
	if _, err := e.applier.Apply(ctx, configMap(e.ns, "target", "a")); err != nil {
		t.Fatal(err)
	}
	read := apply.RefOf(get(t, e.raw, gvkConfigMap, e.ns, "target"))

	// Someone changes it after the read.
	changed := &corev1.ConfigMap{}
	if err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "target"}, changed); err != nil {
		t.Fatal(err)
	}
	changed.Data["value"] = "b"
	if err := e.raw.Update(ctx, changed); err != nil {
		t.Fatal(err)
	}
	var pre *apply.PreconditionError
	if err := e.applier.Delete(ctx, read); !errors.As(err, &pre) {
		t.Fatalf("delete on a stale resourceVersion: err = %v, want a precondition failure", err)
	}
	get(t, e.raw, gvkConfigMap, e.ns, "target")

	// A different object under the same name.
	stale := apply.RefOf(get(t, e.raw, gvkConfigMap, e.ns, "target"))
	if err := e.raw.Delete(ctx, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := e.applier.Apply(ctx, configMap(e.ns, "target", "c")); err != nil {
		t.Fatal(err)
	}
	if err := e.applier.Delete(ctx, stale); !errors.As(err, &pre) {
		t.Fatalf("delete with the UID of a replaced object: err = %v, want a precondition failure", err)
	}
	replacement := get(t, e.raw, gvkConfigMap, e.ns, "target")
	if replacement.GetUID() == stale.UID {
		t.Fatal("the replacement has the old UID")
	}

	if err := e.applier.Delete(ctx, apply.RefOf(replacement)); err != nil {
		t.Fatalf("delete with the identity just read: %v", err)
	}
	waitFor(t, time.Minute, "the ConfigMap to be gone", func() (bool, error) {
		err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "target"}, &corev1.ConfigMap{})
		return apierrors.IsNotFound(err), err
	})
}

// ownedNames lists the children of the owner, as kind/name, from the API server.
func ownedNames(t *testing.T, e *env) []string {
	t.Helper()
	var out []string
	for _, kind := range ownedKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
		if err := e.raw.List(context.Background(), list, client.InNamespace(e.ns),
			client.MatchingLabels{apply.LabelOwnerUID: ownerUID}); err != nil {
			t.Fatal(err)
		}
		for _, item := range list.Items {
			if item.GetDeletionTimestamp() != nil {
				continue
			}
			out = append(out, kind.Kind+"/"+item.GetName())
		}
	}
	sort.Strings(out)
	return out
}

func desiredNames(desired []apply.Desired) []string {
	var out []string
	for _, d := range desired {
		out = append(out, d.Object.GetKind()+"/"+d.Object.GetName())
	}
	sort.Strings(out)
	return out
}

// TestInterruptedApplyConvergesWithoutOrphans: the operator dies at every write of a release
// change, before the write is sent and after the API server accepted it with the answer
// lost. A new operator process on the same journal converges to exactly the desired set,
// and the server keeps answering through all of it.
func TestInterruptedApplyConvergesWithoutOrphans(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "apply-interrupted")
	s := server{ns: e.ns, text: "v1", replicas: 2}
	v1 := append(s.desired(), worker(e.ns, "jobs-a", "a"), configMap(e.ns, "settings", "one"))
	v2 := append(s.desired(), worker(e.ns, "jobs-b", "b"), configMap(e.ns, "settings", "two"))

	revision := int64(1)
	if err := e.applyAll(ctx, v1); err != nil {
		t.Fatal(err)
	}
	waitHealthy(t, e.raw, e.ns)
	tr := startTraffic(t, host(e.ns))
	waitServing(t, tr, "v1")

	// The writes of one clean change, v1 to v2.
	revision++
	e.restart(revision, 0, false)
	if err := e.applyAll(ctx, v2); err != nil {
		t.Fatal(err)
	}
	steps := e.writer.Writes()
	if steps == 0 {
		t.Fatal("the change from v1 to v2 sent no write")
	}
	t.Logf("a clean change from v1 to v2 takes %d writes", steps)
	tr.reset()

	runs := 0
	for _, lose := range []bool{false, true} {
		for at := 1; at <= steps; at++ {
			// Back to v1, then v2 with the operator dying at write `at`.
			revision++
			e.restart(revision, 0, false)
			if err := e.applyAll(ctx, v1); err != nil {
				t.Fatalf("back to v1: %v", err)
			}
			revision++
			e.restart(revision, at, lose)
			if err := e.applyAll(ctx, v2); !errors.Is(err, errCrash) {
				t.Fatalf("write %d (lost answer %v): err = %v, want the injected crash", at, lose, err)
			}
			e.restart(revision, 0, false)
			if err := e.applyAll(ctx, v2); err != nil {
				t.Fatalf("write %d (lost answer %v): the next process did not converge: %v", at, lose, err)
			}
			got, want := ownedNames(t, e), desiredNames(v2)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("write %d (lost answer %v): children %v, want %v", at, lose, got, want)
			}
			for _, d := range v2 {
				live := get(t, e.raw, d.Object.GroupVersionKind(), e.ns, d.Object.GetName())
				if live.GetLabels()[apply.LabelRevision] != fmt.Sprint(revision) {
					t.Errorf("write %d (lost answer %v): %s/%s holds revision %s, want %d", at, lose,
						d.Object.GetKind(), d.Object.GetName(), live.GetLabels()[apply.LabelRevision], revision)
				}
			}
			runs++
		}
	}
	w := tr.reset()
	if w.failures != 0 {
		t.Errorf("%d requests failed while the operator died %d times; first: %s", w.failures, runs, w.first)
	}
	if w.answers["v1"] == 0 || w.answers["v1"] != w.total() {
		t.Errorf("answers %v, want only v1", w.answers)
	}
	t.Logf("interruptions: %d (%d writes, before and after the answer); requests: %d, failed: %d",
		runs, steps, w.total(), w.failures)
}

// TestAdmittedCreateDelaysDeletionConfirmation: a CREATE the API server admitted and holds
// (here, in a validating webhook) keeps the absence of the environment unconfirmed until the
// audit log shows the request ended; then the object it created is found and removed.
func TestAdmittedCreateDelaysDeletionConfirmation(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "apply-admitted")
	hold := startHoldingWebhook(t, e.ns)

	created := make(chan error, 1)
	go func() {
		// The operator that sent it dies; nobody reads this answer.
		_, err := e.applier.Apply(ctx, configMap(e.ns, "held-settings", "x"))
		created <- err
	}()
	hold.waitHeld(t)

	// A new operator process sees no object, and one operation without an end.
	e.restart(1, 0, false)
	kinds := []schema.GroupVersionKind{gvkConfigMap}
	if err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "held-settings"}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the held ConfigMap is already stored (err %v)", err)
	}
	absent, err := e.applier.ConfirmAbsence(ctx, e.ns, kinds)
	if absent || !errors.Is(err, apply.ErrIndeterminate) {
		t.Fatalf("absence while a CREATE is held: absent=%v err=%v, want unconfirmed and indeterminate", absent, err)
	}

	hold.release()
	if err := <-created; err != nil {
		t.Fatalf("the held CREATE: %v", err)
	}
	cm := get(t, e.raw, gvkConfigMap, e.ns, "held-settings")
	if _, err := e.applier.Resolve(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.applier.Prune(ctx, e.ns, kinds, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "absence confirmed", func() (bool, error) {
		absent, err := e.applier.ConfirmAbsence(ctx, e.ns, kinds)
		return absent, err
	})
	if err := e.raw.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: cm.GetName()}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("absence confirmed while %s exists (err %v)", cm.GetName(), err)
	}
}
