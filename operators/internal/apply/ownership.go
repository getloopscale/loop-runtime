// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
		owned, err := fieldSet(e)
		if err != nil {
			return nil, false, err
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

func fieldSet(e metav1.ManagedFieldsEntry) (*fieldpath.Set, error) {
	owned := &fieldpath.Set{}
	if e.FieldsV1 == nil {
		return fieldpath.NewSet(), nil
	}
	if err := owned.FromJSON(bytes.NewReader(e.FieldsV1.Raw)); err != nil {
		return nil, fmt.Errorf("managed fields of %s: %w", e.Manager, err)
	}
	return owned, nil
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

// appliedFields returns the fields manager owns through server side apply on obj.
func appliedFields(obj *unstructured.Unstructured, manager string) (*fieldpath.Set, error) {
	for _, e := range obj.GetManagedFields() {
		if e.Manager == manager && e.Operation == metav1.ManagedFieldsOperationApply {
			return fieldSet(e)
		}
	}
	return fieldpath.NewSet(), nil
}

// sameOwnedFields reports whether manager owns, through apply, the same fields on a and b.
func sameOwnedFields(a, b *unstructured.Unstructured, manager string) (bool, error) {
	fa, err := appliedFields(a, manager)
	if err != nil {
		return false, err
	}
	fb, err := appliedFields(b, manager)
	if err != nil {
		return false, err
	}
	return fa.Equals(fb), nil
}

// ownersOf returns the managers, as manager/operation, that own the field at path on obj.
func ownersOf(obj *unstructured.Unstructured, path string) ([]string, error) {
	want := fieldpath.MakePathOrDie(toAny(strings.Split(path, "."))...)
	var out []string
	for _, e := range obj.GetManagedFields() {
		set, err := fieldSet(e)
		if err != nil {
			return nil, err
		}
		if set.Has(want) {
			out = append(out, e.Manager+"/"+string(e.Operation))
		}
	}
	return out, nil
}

// ownerEntries returns the managed fields entries that own path.
func ownerEntries(obj *unstructured.Unstructured, path string) ([]metav1.ManagedFieldsEntry, error) {
	want := fieldpath.MakePathOrDie(toAny(strings.Split(path, "."))...)
	var out []metav1.ManagedFieldsEntry
	for _, e := range obj.GetManagedFields() {
		set, err := fieldSet(e)
		if err != nil {
			return nil, err
		}
		if set.Has(want) {
			out = append(out, e)
		}
	}
	return out, nil
}

func toAny(parts []string) []any {
	out := make([]any, len(parts))
	for i, p := range parts {
		out[i] = p
	}
	return out
}

// releaseCreateFields writes the cut-down managed fields of live, journaled and on condition
// that it is still the resourceVersion read, and returns the object as stored. The write
// changes ownership only. A lost one is redone by the next Apply, which finds the create
// manager still owning more than the create-only paths.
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
	if err := a.patchAs(ctx, out, ref, patch, ManagerCreate); err != nil {
		return nil, err
	}
	return out, nil
}
