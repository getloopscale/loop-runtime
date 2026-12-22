// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// A root still routed (a router replica installs it) is not retired: the store asks Drained,
// with the roots' namespace, and refuses the plan on its answer.
func TestRetirementWaitsUntilTheRootIsDrained(t *testing.T) {
	env := environment(t, "drained")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	var asked []string
	routed := errors.New("router pod traefik/traefik-b installs srv-r1")
	s := &roots.Store{Writes: writes(), Drained: func(_ context.Context, namespace string, root roots.Root) error {
		asked = append(asked, namespace+"/"+root.Name)
		return routed
	}}
	_, err := s.PlanRetire(ctx, env, 1, "srv-r1")
	if !errors.Is(err, roots.ErrNotRetirable) || !strings.Contains(err.Error(), routed.Error()) {
		t.Fatalf("srv-r1 was decided retirable while routed: %v", err)
	}
	if len(asked) != 1 || asked[0] != env+"/srv-r1" {
		t.Fatalf("Drained was asked %v, want %s/srv-r1 once", asked, env)
	}
	s.Drained = func(context.Context, string, roots.Root) error { return nil }
	if _, err := s.PlanRetire(ctx, env, 1, "srv-r1"); err != nil {
		t.Fatalf("srv-r1 once drained: %v", err)
	}
}

// A write admitted in the roots' namespace and not yet stored (an IngressRoute that still
// names srv-r1, say) may land after Drained read the routes: the store does not ask Drained
// until it ends. A write admitted after the read changes the record, which the commit refuses.
func TestRetirementWaitsForThePendingWritesOfTheNamespace(t *testing.T) {
	env := environment(t, "routewrite")
	ctx := context.Background()
	confirmed(t, env, 1, 1, component("srv", "a"))
	confirmed(t, env, 1, 2, component("srv", "b"))
	if err := writes().Admit(ctx, env, barrier.Attempt{ID: "route", Writer: "loop-runtime-operator", Verb: barrier.VerbUpdate,
		Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutes", Namespace: env, Name: "app", Generation: 1}); err != nil {
		t.Fatal(err)
	}
	s := &roots.Store{Writes: writes(), Drained: func(context.Context, string, roots.Root) error { return nil }}
	_, err := s.PlanRetire(ctx, env, 1, "srv-r1")
	if !errors.Is(err, roots.ErrNotRetirable) || !strings.Contains(err.Error(), "write route") {
		t.Fatalf("srv-r1 was decided retirable with a write of its namespace pending: %v", err)
	}
	// Without a Drained check the store knows nothing of routes and keeps its rule: only the
	// root's own writes and its dependents' hold it.
	if _, err := store().PlanRetire(ctx, env, 1, "srv-r1"); err != nil {
		t.Fatalf("srv-r1 without a Drained check: %v", err)
	}
}
