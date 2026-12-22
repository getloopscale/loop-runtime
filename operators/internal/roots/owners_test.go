// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots_test

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// dependent is a controller's CREATE of an object that names root as its owner, the way
// cert-manager writes the Secret of a Certificate.
func dependent(t *testing.T, env, name, root string) barrier.Attempt {
	t.Helper()
	owner := object(t, env, root)
	return barrier.Attempt{ID: "dependent-" + name, Writer: "controller", Verb: barrier.VerbCreate, Version: "v1",
		Resource: "configmaps", Namespace: env, Name: name, UID: types.UID("uid-" + name), Controller: true,
		Owners: []barrier.OwnerRef{{APIVersion: "v1", Name: root, UID: owner.UID}}}
}

func admitting() *barrier.Store {
	s := writes()
	s.Admissible = roots.LiveOwners
	return s
}

// srv-r1 is retiring: a write that would add a dependent to it is refused at admission, by
// the owner's UID or by its group and name, while a dependent of the live srv-r2 is admitted.
func TestDependentOfARootThatIsNotLiveIsRefused(t *testing.T) {
	env := environment(t, "owner")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	retire(t, env, 1, "srv-r1")
	byUID := dependent(t, env, "late-secret", "srv-r1")
	if err := admitting().Admit(ctx, env, byUID); !errors.Is(err, roots.ErrOwnerNotLive) {
		t.Fatalf("a dependent of the retiring srv-r1 was admitted: %v", err)
	}
	byName := dependent(t, env, "named-secret", "srv-r1")
	byName.Owners[0].UID = "another-uid"
	if err := admitting().Admit(ctx, env, byName); !errors.Is(err, roots.ErrOwnerNotLive) {
		t.Fatalf("a dependent naming the retiring srv-r1 by name was admitted: %v", err)
	}
	if err := admitting().Admit(ctx, env, dependent(t, env, "live-secret", "srv-r2")); err != nil {
		t.Fatalf("a dependent of the retained srv-r2: %v", err)
	}
	if pending := record(t, env).Pending; len(pending) != 1 {
		t.Fatalf("the record holds %d pending writes, want the dependent of srv-r2 only: %+v", len(pending), pending)
	}
}

// A controller's write that adds a dependent to srv-r1 is pending: srv-r1 is not retired
// until the write ends, so the dependent cannot land after the root is gone.
func TestRetirementWaitsForAPendingDependentWrite(t *testing.T) {
	env := environment(t, "issuing")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	a := dependent(t, env, "renewed-secret", "srv-r1")
	if err := admitting().Admit(ctx, env, a); err != nil {
		t.Fatal(err)
	}
	_, err := store().PlanRetire(ctx, env, 1, "srv-r1")
	refusedAs(t, err, roots.ErrNotRetirable, env, "srv-r1", roots.StateRetained)
	ev, ok := barrier.FromAnswer(a.ID, nil)
	if !ok {
		t.Fatal("a 2xx answer is not evidence")
	}
	if err := writes().Resolve(ctx, env, ev); err != nil {
		t.Fatal(err)
	}
	retire(t, env, 1, "srv-r1")
}

func record(t *testing.T, env string) barrier.Record {
	t.Helper()
	r, err := writes().Get(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// An environment whose record holds no roots has no root that could be retiring: a write
// naming an owner there is admitted.
func TestDependentInAnEnvironmentWithoutRootsIsAdmitted(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "rootless-"}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, ns.Name, 1, ns.Name); err != nil {
		t.Fatal(err)
	}
	a := barrier.Attempt{ID: "rootless", Writer: "controller", Verb: barrier.VerbCreate, Version: "v1", Resource: "secrets",
		Namespace: ns.Name, Name: "issued", UID: "uid-issued", Controller: true,
		Owners: []barrier.OwnerRef{{APIVersion: "cert-manager.io/v1", Name: "a", UID: "uid-a"}}}
	if err := admitting().Admit(ctx, ns.Name, a); err != nil {
		t.Fatalf("a dependent in an environment without roots: %v", err)
	}
}
