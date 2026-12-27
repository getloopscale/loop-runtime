// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// labelledNamespace creates, as an admin, a namespace with the environment's label.
func labelledNamespace(t *testing.T, env, name string) *corev1.Namespace {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{testLabel: fixtureID, barrier.EnvironmentLabel: env}}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	return ns
}

// setKey writes one key of the record's ConfigMap as an admin, past the store, or removes it
// for an empty value: a state no path of the operator writes, for the admission's own checks.
func setKey(t *testing.T, env, key, value string) {
	t.Helper()
	ctx := context.Background()
	cm := &corev1.ConfigMap{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: platformNamespace, Name: barrier.Name(env)}, cm); err != nil {
		t.Fatal(err)
	}
	if value == "" {
		delete(cm.Data, key)
	} else {
		cm.Data[key] = value
	}
	if err := admin.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
}

// setPhase writes the record's phase as an admin, as a proof leaves it.
func setPhase(t *testing.T, env string, phase barrier.Phase) {
	t.Helper()
	setKey(t, env, "phase", string(phase))
}

// The cell's retirement deletes an environment's namespace as the operator. The cleanup
// admission admits that DELETE only for the name and UID the operator put on record once the
// record was Closing and drained, and only while it is: never on an open record, with a write
// pending, for a namespace the record does not name, for one created again under the name,
// or once the record is Deleted.
func TestOperatorDeletesAnEnvironmentsNamespaceOnlyOnceItsRecordDrained(t *testing.T) {
	ctx := context.Background()
	op := operatorClient(t)
	env := fixtureName("retired")
	ns := labelledNamespace(t, env, env+"-a")
	other := labelledNamespace(t, env, env+"-b")
	if err := adminStore().Open(ctx, env, 1, ns.Name); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, n *corev1.Namespace) {
		t.Helper()
		err := op.Delete(ctx, n.DeepCopy(), client.DryRunAll)
		if err == nil || !strings.Contains(err.Error(), barrier.CleanupWebhookName) {
			t.Errorf("%s: the DELETE of %s answered %v, want a refusal by the cleanup admission", what, n.Name, err)
		}
	}
	// The deletions written past the store, on a record that is not drained yet, admit nothing
	// until it is, and the record must still name the namespace.
	setKey(t, env, "deleting", fmt.Sprintf(`["%s/%s","%s/%s"]`, ns.Name, ns.UID, other.Name, other.UID))
	refused("an open record", ns)
	if err := adminStore().MarkDeleting(ctx, env, ns.Name, ns.UID); !errors.Is(err, barrier.ErrNotDrained) {
		t.Errorf("the deletion put on an open record: %v, want %v", err, barrier.ErrNotDrained)
	}

	id, err := barrier.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Admit(ctx, env, barrier.Attempt{ID: id, Writer: operatorName, Verb: barrier.VerbCreate, Version: "v1",
		Resource: "configmaps", Namespace: ns.Name, Name: "late", Generation: 1}); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}
	refused("a closed record with a write pending", ns)
	if err := adminStore().Resolve(ctx, env, barrier.Evidence{Attempt: id, Kind: barrier.EvidenceAnswer, Code: 403}); err != nil {
		t.Fatal(err)
	}
	if r := record(t, env); !r.Drained() {
		t.Fatalf("the record is %s with %v pending, want it drained", r.Phase, r.PendingIDs())
	}
	refused("a namespace the record does not name", other)
	setKey(t, env, "deleting", "")
	refused("a namespace whose deletion is not on record", ns)
	if err := adminStore().MarkDeleting(ctx, env, ns.Name, ns.UID); err != nil {
		t.Fatal(err)
	}
	if err := op.Delete(ctx, ns.DeepCopy(), client.DryRunAll); err != nil {
		t.Errorf("the DELETE of %s on a drained record with its deletion: %v", ns.Name, err)
	}
	if err := op.Delete(ctx, ns.DeepCopy()); err != nil {
		t.Fatalf("the DELETE of %s: %v", ns.Name, err)
	}
	if err := endNamespace(ctx, admin, ns.Name); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "namespace "+ns.Name+" to go", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: ns.Name}, &corev1.Namespace{}))
	})
	// Created again under the name with the environment's label, it is another namespace.
	again := labelledNamespace(t, env, ns.Name)
	refused("a namespace created again under the name", again)
	if err := adminStore().MarkDeleting(ctx, env, again.Name, again.UID); !errors.Is(err, barrier.ErrNamespaceReplaced) {
		t.Errorf("the deletion of the namespace created again went on record: %v, want %v", err, barrier.ErrNamespaceReplaced)
	}
	setPhase(t, env, barrier.PhaseDeleted)
	refused("a Deleted record", again)
	if err := endNamespace(ctx, admin, again.Name); err != nil {
		t.Fatal(err)
	}

	// A Deleted record admits no DELETE, not even of the name and UID it put on record.
	done := fixtureName("retired")
	kept := labelledNamespace(t, done, done+"-a")
	if err := adminStore().Open(ctx, done, 1, kept.Name); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, done); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().MarkDeleting(ctx, done, kept.Name, kept.UID); err != nil {
		t.Fatal(err)
	}
	setPhase(t, done, barrier.PhaseDeleted)
	refused("a Deleted record with the deletion on record", kept)
	if err := endNamespace(ctx, admin, kept.Name); err != nil {
		t.Fatal(err)
	}
}

// An environment whose record names no namespace (the cell never provisioned it) is proved
// absent once a live list finds no namespace with its label: a list from a cache, which can
// miss a namespace created a moment ago, never stands in for it. The record keeps the listing
// that proved it.
func TestAnEnvironmentWithNoNamespaceIsProvedAbsentOnALiveList(t *testing.T) {
	ctx := context.Background()
	env := fixtureName("nothing")
	if err := adminStore().Open(ctx, env, 1); err != nil {
		t.Fatal(err)
	}
	if err := adminStore().Close(ctx, env); err != nil {
		t.Fatal(err)
	}

	// A namespace with the label refuses the proof, even through a client whose list of
	// namespaces comes back empty, as a stale cache's would.
	ns := labelledNamespace(t, env, env+"-late")
	base, err := client.NewWithWatch(adminCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	stale := verifier(t)
	stale.Client = interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.NamespaceList); ok {
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	if err := stale.Finish(ctx, adminStore(), env); !errors.Is(err, barrier.ErrNotAbsent) {
		t.Fatalf("the proof with a labelled namespace behind a stale list: %v, want %v", err, barrier.ErrNotAbsent)
	}
	if r := record(t, env); r.Phase != barrier.PhaseClosing {
		t.Fatalf("the record is %s, want it still closing", r.Phase)
	}
	if err := endNamespace(ctx, admin, ns.Name); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "namespace "+ns.Name+" to go", func() bool {
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKey{Name: ns.Name}, &corev1.Namespace{}))
	})
	if err := verifier(t).Finish(ctx, adminStore(), env); err != nil {
		t.Fatalf("the proof of an environment with no namespace: %v", err)
	}
	r := record(t, env)
	if r.Phase != barrier.PhaseDeleted {
		t.Fatalf("the record is %s, want Deleted", r.Phase)
	}
	// The listing that proved it stays on the record, for the agent's confirmation and an audit.
	if r.AbsenceListing == nil || r.AbsenceListing.ResourceVersion == "" || r.AbsenceListing.Namespaces != 0 {
		t.Fatalf("the Deleted record keeps the listing %+v, want the live list's resourceVersion and no namespace", r.AbsenceListing)
	}
}
