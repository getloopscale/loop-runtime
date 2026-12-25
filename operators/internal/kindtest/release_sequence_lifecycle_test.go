// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// lifecycleStandIn stands in for the steps of §6.2 after the effects, which no production
// code takes yet: confirm a revision whose objects are all applied, abandon one the effects
// stalled, retire the roots no revision uses. It composes the roots' lifecycle and Deleter,
// one decision per step, each read again from the API server. The release sequence tests pass
// with it only as far as the effects are concerned; the change that brings these steps to
// production removes this file (releaseprop.TestLifecycleStandInLeavesWithTheRealLifecycle
// fails until it does).
type lifecycleStandIn struct {
	env, ns string
	rs      *roots.Store
	del     *roots.Deleter
	dyn     dynamic.Interface
}

var ownershipRoots = schema.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: loopruntimev1.GroupVersion.Version, Resource: "ownershiproots"}

// errWaiting is a step that changed nothing because the cell has not caught up yet: a root
// whose dependents the garbage collector is still deleting.
var errWaiting = fmt.Errorf("waiting for the garbage collector")

// confirm makes revision rev the one that serves.
func (l *lifecycleStandIn) confirm(ctx context.Context, rev int64) error {
	return l.rs.Confirm(ctx, l.env, 1, rev)
}

// abandon gives up revision rev, which the effects stalled for the reason of c.
func (l *lifecycleStandIn) abandon(ctx context.Context, rev int64, c *metav1.Condition) error {
	if err := l.rs.Abandon(ctx, l.env, 1, rev); err != nil {
		return fmt.Errorf("abandon revision %d, which stalled with %s: %w", rev, c.Reason, err)
	}
	return nil
}

// retire takes the next step of the retirement of the roots no revision uses: decide one, or
// move one decided towards Gone. It reports settled when none is left.
func (l *lifecycleStandIn) retire(ctx context.Context, r roots.Record) (bool, error) {
	protected := r.Protected()
	names := make([]string, 0, len(r.Roots))
	for name := range r.Roots {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		root := r.Roots[name]
		switch root.State {
		case roots.StatePreparing, roots.StateRetained:
			if protected[name] {
				continue
			}
			plan, err := l.rs.PlanRetire(ctx, l.env, 1, name)
			if err != nil {
				return false, err
			}
			return false, l.rs.CommitRetire(ctx, plan)
		case roots.StateRetiring, roots.StateTerminating:
			st, err := l.del.Delete(ctx, l.env, name)
			if err == nil && st == roots.StateTerminating {
				return false, fmt.Errorf("%w: %s", errWaiting, name)
			}
			return false, err
		}
	}
	return true, nil
}

// activeRoots are the UIDs of the roots of the confirmed revision and of every root the
// environment ever had.
func activeRoots(r roots.Record) (active, all map[types.UID]bool) {
	active, all = map[types.UID]bool{}, map[types.UID]bool{}
	for _, root := range r.Roots {
		if root.UID != "" {
			all[root.UID] = true
		}
	}
	for _, name := range r.Snapshots[r.Confirmed] {
		if uid := r.Roots[name].UID; uid != "" && r.Confirmed != 0 {
			active[uid] = true
		}
	}
	return active, all
}

// confirmedComponents are the components of the confirmed revision with their content.
func confirmedComponents(r roots.Record) map[string]string {
	out := map[string]string{}
	if r.Confirmed == 0 {
		return out
	}
	for c, name := range r.Snapshots[r.Confirmed] {
		out[c] = r.Roots[name].Content
	}
	return out
}
