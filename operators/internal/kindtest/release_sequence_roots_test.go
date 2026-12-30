// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

var ownershipRoots = schema.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: loopruntimev1.GroupVersion.Version, Resource: "ownershiproots"}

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
