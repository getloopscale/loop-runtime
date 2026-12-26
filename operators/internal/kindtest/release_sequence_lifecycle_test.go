// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// lifecycleStandIn stands in for the step of §6.2 after the effects that no production code
// takes yet: retire the roots no revision uses. It composes the roots' lifecycle and Deleter,
// one decision per step, each read again from the API server. Confirming and giving up a
// revision are production's (releaseapply Settle). The change that brings the retirement to
// production removes this file (releaseprop.TestLifecycleStandInLeavesWithTheRealLifecycle
// fails until it does, and fails as soon as the stand-in takes a step production takes).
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
