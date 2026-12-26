// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

const leaderGenerationPolicy = "loop-runtime-leader-generation"

func leaderGeneration(generation string, extra map[string]string) *corev1.ConfigMap {
	data := map[string]string{"generation": generation}
	for k, v := range extra {
		data[k] = v
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: celltest.PlatformNamespace, Name: barrier.LeaderGenerationName},
		Data:       data,
	}
}

// The leader generation is the operator's alone: it starts at 1, grows by one at each
// acquisition, holds nothing else, and no one deletes it, the operator and an administrator
// included.
func TestOnlyTheOperatorRaisesTheLeaderGenerationByOne(t *testing.T) {
	c := startCell(t)
	ctx := context.Background()
	c.awaitRefusal(t, "the leader generation policy", func() error {
		return c.admin.Create(ctx, leaderGeneration("1", nil), client.DryRunAll)
	}, leaderGenerationPolicy, "Only the cell operator writes the leader generation")

	expectPolicy(t, "the operator's create at 2", c.operator.Create(ctx, leaderGeneration("2", nil)),
		leaderGenerationPolicy, "starts at 1 and grows by one")
	expectPolicy(t, "the operator's create with another key", c.operator.Create(ctx, leaderGeneration("1", map[string]string{"holder": "me"})),
		leaderGenerationPolicy, "holds one positive integer")

	g := barrier.Generations{Client: c.operator, Namespace: celltest.PlatformNamespace}
	for want := int64(1); want <= 2; want++ {
		if got, err := g.Next(ctx); err != nil || got != want {
			t.Fatalf("the operator's acquisition %d: generation %d, %v; want %d", want, got, err, want)
		}
	}

	stored := func(t *testing.T) *corev1.ConfigMap {
		t.Helper()
		cm := &corev1.ConfigMap{}
		if err := c.admin.Get(ctx, client.ObjectKey{Namespace: celltest.PlatformNamespace, Name: barrier.LeaderGenerationName}, cm); err != nil {
			t.Fatal(err)
		}
		return cm
	}
	update := func(c client.Client, generation string, extra map[string]string) error {
		cm := stored(t)
		cm.Data = leaderGeneration(generation, extra).Data
		return c.Update(ctx, cm)
	}
	expectPolicy(t, "the operator's update past the next generation", update(c.operator, "4", nil),
		leaderGenerationPolicy, "starts at 1 and grows by one")
	expectPolicy(t, "the operator's update back to 1", update(c.operator, "1", nil),
		leaderGenerationPolicy, "starts at 1 and grows by one")
	expectPolicy(t, "the operator's update with another key", update(c.operator, "3", map[string]string{"holder": "me"}),
		leaderGenerationPolicy, "holds one positive integer")
	expectPolicy(t, "an administrator's update to the next generation", update(c.admin, "3", nil),
		leaderGenerationPolicy, "Only the cell operator writes the leader generation")
	// The operator's Role grants no delete of a ConfigMap: RBAC refuses it before the policy.
	if v := classify(c.operator.Delete(ctx, stored(t))); v.cause != "rbac" {
		t.Errorf("the operator's delete: %s, want a refusal by RBAC", v)
	}
	expectPolicy(t, "an administrator's delete", c.admin.Delete(ctx, stored(t)),
		leaderGenerationPolicy, "No one deletes the leader generation")
	if got := stored(t).Data["generation"]; got != "2" {
		t.Fatalf("the leader generation is %q after the refused writes, want 2", got)
	}
}

// Two acquisitions that read the same leader generation raise it once: the second write is
// conditional on that read, and its leader gets no generation. Both when the counter is
// created and when it is raised.
func TestTwoAcquisitionsOnOneReadRaiseTheLeaderGenerationOnce(t *testing.T) {
	c := startCell(t)
	ctx := context.Background()
	c.awaitRefusal(t, "the leader generation policy", func() error {
		return c.admin.Create(ctx, leaderGeneration("1", nil), client.DryRunAll)
	}, leaderGenerationPolicy, "Only the cell operator writes the leader generation")
	watching, err := client.NewWithWatch(c.cell.ConfigAs(celltest.ServiceAccount(operatorSA)), client.Options{Scheme: c.cell.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	other := barrier.Generations{Client: c.operator, Namespace: celltest.PlatformNamespace}
	for _, step := range []struct {
		what string
		want int64
	}{{"the counter is created", 1}, {"the counter is raised", 2}} {
		var got int64
		var gotErr error
		raced := false
		// The other acquisition runs to its end between this one's read and its write.
		race := func() {
			if !raced {
				raced = true
				got, gotErr = other.Next(ctx)
			}
		}
		late := barrier.Generations{Namespace: celltest.PlatformNamespace, Client: interceptor.NewClient(watching, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				race()
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				race()
				return c.Update(ctx, obj, opts...)
			},
		})}
		if n, err := late.Next(ctx); !errors.Is(err, barrier.ErrGenerationTaken) {
			t.Fatalf("%s: the acquisition whose read the other one raised past got generation %d, %v; want %v", step.what, n, err, barrier.ErrGenerationTaken)
		}
		if gotErr != nil || got != step.want {
			t.Fatalf("%s: the other acquisition got generation %d, %v; want %d", step.what, got, gotErr, step.want)
		}
		cm := &corev1.ConfigMap{}
		if err := c.admin.Get(ctx, client.ObjectKey{Namespace: celltest.PlatformNamespace, Name: barrier.LeaderGenerationName}, cm); err != nil {
			t.Fatal(err)
		}
		if cm.Data["generation"] != map[int64]string{1: "1", 2: "2"}[step.want] {
			t.Fatalf("%s: stored generation %q, want %d: raised once", step.what, cm.Data["generation"], step.want)
		}
	}
}
