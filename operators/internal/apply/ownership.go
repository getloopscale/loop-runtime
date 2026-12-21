// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// releaseCreateOwnership returns the managed fields with the create manager's entry cut down
// to the create-only paths and the operation annotation, and whether anything changed. A
// CREATE makes its manager own every field it sent; left that way, a declarative apply that
// later changes one of them, or that sends a list the API server completed with defaults,
// conflicts with it.
//
// The entry is never emptied. An object whose managed fields are cleared has every field
// given to "before-first-apply" on the next apply, and the conflict comes back under that
// name. The operation annotation, written at CREATE only, keeps the entry alive.
func releaseCreateOwnership(entries []metav1.ManagedFieldsEntry, createOnly [][]string) ([]metav1.ManagedFieldsEntry, bool, error) {
	out := make([]metav1.ManagedFieldsEntry, 0, len(entries))
	changed := false
	for _, e := range entries {
		if e.Manager != ManagerCreate || e.Operation != metav1.ManagedFieldsOperationUpdate || e.FieldsV1 == nil {
			out = append(out, e)
			continue
		}
		owned := &fieldpath.Set{}
		if err := owned.FromJSON(bytes.NewReader(e.FieldsV1.Raw)); err != nil {
			return nil, false, fmt.Errorf("managed fields of %s: %w", ManagerCreate, err)
		}
		keep := fieldpath.NewSet()
		kept := append([][]string{{"metadata", "annotations", AnnotationOperation}}, createOnly...)
		owned.Iterate(func(p fieldpath.Path) {
			for _, prefix := range kept {
				if underPath(p, prefix) {
					keep.Insert(p.Copy())
					return
				}
			}
		})
		if keep.Equals(owned) {
			out = append(out, e)
			continue
		}
		if keep.Empty() {
			return nil, false, fmt.Errorf("%s owns neither %s nor a create-only path, so its entry cannot be kept", ManagerCreate, AnnotationOperation)
		}
		changed = true
		raw, err := keep.ToJSON()
		if err != nil {
			return nil, false, fmt.Errorf("managed fields of %s: %w", ManagerCreate, err)
		}
		e.FieldsV1 = &metav1.FieldsV1{Raw: raw}
		out = append(out, e)
	}
	return out, changed, nil
}

// underPath reports whether p lies at or below the field path prefix.
func underPath(p fieldpath.Path, prefix []string) bool {
	if len(p) < len(prefix) {
		return false
	}
	for i, name := range prefix {
		if p[i].FieldName == nil || *p[i].FieldName != name {
			return false
		}
	}
	return true
}

// releaseCreateFields writes the cut-down managed fields of live, on condition that it is
// still the resourceVersion read, and returns the object as stored. The write changes
// ownership only. A lost one is redone by the next Apply, which finds the create manager
// still owning more than the create-only paths.
func (a *Applier) releaseCreateFields(ctx context.Context, live *unstructured.Unstructured, createOnly [][]string) (*unstructured.Unstructured, error) {
	entries, changed, err := releaseCreateOwnership(live.GetManagedFields(), createOnly)
	if err != nil || !changed {
		return live, err
	}
	ref := RefOf(live)
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"resourceVersion": live.GetResourceVersion(),
		"managedFields":   entries,
	}})
	if err != nil {
		return nil, fmt.Errorf("release create fields of %s: %w", ref, err)
	}
	out := live.DeepCopy()
	if err := a.Writer.Patch(ctx, out, client.RawPatch(types.MergePatchType, patch),
		client.FieldOwner(ManagerCreate)); err != nil {
		return nil, a.writeError(ref, err)
	}
	return out, nil
}
