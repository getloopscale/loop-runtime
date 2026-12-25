// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ResourceAccess is what the cell operator's ClusterRole grants on one resource of the type
// matrix, across the cell.
type ResourceAccess struct {
	Group    string   `json:"group"`
	Resource string   `json:"resource"`
	Verbs    []string `json:"verbs"`
}

// verbOrder is the order the verbs of a ResourceAccess come in, as the chart writes them.
var verbOrder = []string{"get", "list", "watch", "create", "update", "patch", "delete"}

// OperatorAccess is the least the cell operator needs on each resource of the type matrix,
// derived from the contracts, in the order of kindRegistry. A resource the operator neither
// writes nor reads across the cell is left out, and the ClusterRole grants nothing on it:
//
//   - It reads (get, list, watch) a kind it writes, and a kind it reads to check what it
//     applies (Watched).
//   - ApplyServerSide writes with create, update and patch. ApplyCreateOnly creates, and
//     updates and patches only when the operator writes the object again (UpdatesAfterCreate).
//   - It deletes what its deletion rule makes it delete: DeleteBackground and
//     DeleteForegroundNoPods. The garbage collector deletes what is DeleteByOwner.
//
// The operator lists any resource, Secrets included, only in a namespace it holds, through
// the inventory ClusterRole it binds there (#1180); that grant is not part of this.
func OperatorAccess() ([]ResourceAccess, error) {
	verbs := map[schemaResource]map[string]bool{}
	for _, c := range objectContracts {
		k, ok := KindFor(schema.GroupKind{Group: c.Group, Kind: c.Kind})
		if !ok {
			return nil, fmt.Errorf("the contract of %s from %s names an unregistered kind", c.Kind, c.Producer)
		}
		grant := map[string]bool{}
		writes := c.Origin == OriginRenderer || c.Origin == OriginOperator
		if writes || c.Watched {
			grant["get"], grant["list"], grant["watch"] = true, true, true
		}
		switch c.Apply {
		case ApplyServerSide:
			grant["create"], grant["update"], grant["patch"] = true, true, true
		case ApplyCreateOnly:
			grant["create"] = true
			if c.UpdatesAfterCreate {
				grant["update"], grant["patch"] = true, true
			}
		case ApplyNone:
		default:
			return nil, fmt.Errorf("the contract of %s from %s has apply policy %q, which grants nothing known", c.Kind, c.Producer, c.Apply)
		}
		if writes != (c.Apply != ApplyNone) {
			return nil, fmt.Errorf("the contract of %s from %s has origin %s and apply policy %s: the operator writes exactly what it renders or creates", c.Kind, c.Producer, c.Origin, c.Apply)
		}
		switch c.Deletion {
		case DeleteBackground, DeleteForegroundNoPods:
			if !writes {
				return nil, fmt.Errorf("the contract of %s from %s makes the operator delete what it does not write", c.Kind, c.Producer)
			}
			grant["delete"] = true
		case DeleteByOwner, DeleteNever:
		default:
			return nil, fmt.Errorf("the contract of %s from %s has deletion rule %q, which grants nothing known", c.Kind, c.Producer, c.Deletion)
		}
		key := schemaResource{k.Group, k.Resource}
		if verbs[key] == nil {
			verbs[key] = map[string]bool{}
		}
		for v := range grant {
			verbs[key][v] = true
		}
	}
	var out []ResourceAccess
	for _, k := range kindRegistry {
		key := schemaResource{k.Group, k.Resource}
		if len(verbs[key]) == 0 {
			continue
		}
		access := ResourceAccess{Group: k.Group, Resource: k.Resource}
		for _, v := range verbOrder {
			if verbs[key][v] {
				access.Verbs = append(access.Verbs, v)
			}
		}
		out = append(out, access)
	}
	return out, nil
}

// schemaResource is a resource of an API group.
type schemaResource struct{ group, resource string }
