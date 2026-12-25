// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// SnapshotSchemaVersion is the version of the snapshot format this cell reads. The API's
// renderer writes the snapshot (getloopscale/loop-runtime#1397); the shared fixtures in
// api/internal/manifests/testdata/cell-snapshot are what both sides test against.
const SnapshotSchemaVersion = 1

// MaxSnapshotBytes bounds a snapshot: the release's spec, which carries it in base64, must
// stay within the 768 KiB the dispatcher sends (operators/api/v1, the status bounds).
const MaxSnapshotBytes = 512 << 10

var (
	// ErrSnapshotVersion is a snapshot of a schema version this cell does not read. Nothing
	// of it is applied.
	ErrSnapshotVersion = errors.New("snapshot schema version is not one this cell reads")
	// ErrSnapshotInvalid is a snapshot that breaks the format.
	ErrSnapshotInvalid = errors.New("snapshot is not valid")
	// ErrSnapshotNotCanonical is a snapshot whose bytes are not the canonical encoding of
	// what they hold: two encodings of one content would have two digests.
	ErrSnapshotNotCanonical = errors.New("snapshot is not canonically encoded")
)

// Snapshot is a revision's content, as the API's delivery outbox holds it: the ownership
// roots of the revision and the objects that hang from each.
type Snapshot struct {
	SchemaVersion int `json:"schemaVersion"`
	// Roots are sorted by name.
	Roots []SnapshotRoot `json:"roots"`
	// Objects are sorted by root, apiVersion, kind and name.
	Objects []SnapshotObject `json:"objects"`
}

// SnapshotRoot is one unit of the revision. Its name is the unit's identity in the
// environment, stable across revisions; two revisions with the same name and content reuse
// its root.
type SnapshotRoot struct {
	Name    string                      `json:"name"`
	Unit    loopruntimev1.OwnershipUnit `json:"unit"`
	Content string                      `json:"content"`
	// RefersTo are the roots of the same snapshot this one uses, sorted.
	RefersTo []string `json:"refersTo"`
}

// SnapshotObject is one object of the revision and the root it hangs from. The manifest has
// no owner references and no environment labels: the cell sets both.
type SnapshotObject struct {
	Root     string         `json:"root"`
	Manifest map[string]any `json:"manifest"`
}

var (
	digestPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	rootNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	units           = []loopruntimev1.OwnershipUnit{
		loopruntimev1.OwnershipUnitComponent, loopruntimev1.OwnershipUnitWorkload, loopruntimev1.OwnershipUnitCanary,
		loopruntimev1.OwnershipUnitRoutes, loopruntimev1.OwnershipUnitDomain,
	}
)

// ParseSnapshot reads a snapshot. The schema version is read first, and any version but
// SnapshotSchemaVersion is ErrSnapshotVersion. The rest must decode with no unknown field,
// hold valid roots and objects, and be the canonical encoding of what it holds
// (EncodeSnapshot), byte for byte.
func ParseSnapshot(raw []byte) (Snapshot, error) {
	if len(raw) > MaxSnapshotBytes {
		return Snapshot{}, fmt.Errorf("%w: %d bytes, at most %d", ErrSnapshotInvalid, len(raw), MaxSnapshotBytes)
	}
	var head struct {
		SchemaVersion *int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return Snapshot{}, fmt.Errorf("%w: %w", ErrSnapshotInvalid, err)
	}
	if head.SchemaVersion == nil {
		return Snapshot{}, fmt.Errorf("%w: no schemaVersion", ErrSnapshotVersion)
	}
	if *head.SchemaVersion != SnapshotSchemaVersion {
		return Snapshot{}, fmt.Errorf("%w: version %d, this cell reads %d", ErrSnapshotVersion, *head.SchemaVersion, SnapshotSchemaVersion)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	var s Snapshot
	if err := dec.Decode(&s); err != nil {
		return Snapshot{}, fmt.Errorf("%w: %w", ErrSnapshotInvalid, err)
	}
	if dec.More() {
		return Snapshot{}, fmt.Errorf("%w: data after the snapshot", ErrSnapshotInvalid)
	}
	if err := s.validate(); err != nil {
		return Snapshot{}, err
	}
	canonical, err := EncodeSnapshot(s)
	if err != nil {
		return Snapshot{}, err
	}
	if !bytes.Equal(canonical, raw) {
		return Snapshot{}, ErrSnapshotNotCanonical
	}
	return s, nil
}

// EncodeSnapshot is the canonical encoding of a snapshot: encoding/json over the fixed
// fields above, map keys sorted, no insignificant space, numbers as written.
func EncodeSnapshot(s Snapshot) ([]byte, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encode snapshot: %w", err)
	}
	return b, nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrSnapshotInvalid, fmt.Sprintf(format, args...))
}

func (s Snapshot) validate() error {
	if len(s.Roots) == 0 {
		return invalid("no roots")
	}
	known := map[string]SnapshotRoot{}
	for i, r := range s.Roots {
		if !rootNamePattern.MatchString(r.Name) || len(r.Name) > 63 {
			return invalid("root %q: the name is not a DNS label", r.Name)
		}
		if i > 0 && s.Roots[i-1].Name >= r.Name {
			return invalid("roots are not sorted by name, or %q repeats", r.Name)
		}
		if !slices.Contains(units, r.Unit) {
			return invalid("root %s: unit %q is not one of %v", r.Name, r.Unit, units)
		}
		if !digestPattern.MatchString(r.Content) {
			return invalid("root %s: content %q is not a hex SHA-256", r.Name, r.Content)
		}
		if r.RefersTo == nil || !slices.IsSorted(r.RefersTo) || len(slices.Compact(slices.Clone(r.RefersTo))) != len(r.RefersTo) {
			return invalid("root %s: refersTo must be a sorted list without repeats", r.Name)
		}
		known[r.Name] = r
	}
	for _, r := range s.Roots {
		for _, ref := range r.RefersTo {
			if _, ok := known[ref]; !ok {
				return invalid("root %s refers to %s, which the snapshot does not hold", r.Name, ref)
			}
		}
	}
	if cycle := referenceCycle(known); cycle != "" {
		return invalid("the references of the roots form a cycle through %s", cycle)
	}
	if s.Objects == nil {
		return invalid("objects must be a list")
	}
	// An object is one group, kind, namespace and name, whatever version names it: two
	// entries for it would hang it from two roots.
	held := map[[4]string]string{}
	for i, o := range s.Objects {
		if _, ok := known[o.Root]; !ok {
			return invalid("object %d names root %q, which the snapshot does not hold", i, o.Root)
		}
		u := unstructured.Unstructured{Object: o.Manifest}
		if u.GetAPIVersion() == "" || u.GetKind() == "" || u.GetName() == "" {
			return invalid("object %d of root %s has no apiVersion, kind or name", i, o.Root)
		}
		// Read from the map: GetOwnerReferences drops a list it cannot convert.
		if _, ok, _ := unstructured.NestedFieldNoCopy(o.Manifest, "metadata", "ownerReferences"); ok {
			return invalid("%s %s carries owner references: the cell sets the root as its owner", u.GetKind(), u.GetName())
		}
		for _, key := range []string{TenantUIDLabel, ProjectUIDLabel, EnvironmentUIDLabel} {
			if _, ok, _ := unstructured.NestedFieldNoCopy(o.Manifest, "metadata", "labels", key); ok {
				return invalid("%s %s carries label %s: the cell sets the environment's labels", u.GetKind(), u.GetName(), key)
			}
		}
		if n, ok := nonCanonicalNumber(o.Manifest); ok {
			return invalid("%s %s holds the number %s: numbers are integers written in their shortest form", u.GetKind(), u.GetName(), n)
		}
		id := [4]string{u.GroupVersionKind().Group, u.GetKind(), u.GetNamespace(), u.GetName()}
		if first, ok := held[id]; ok {
			return invalid("%s %s is held twice, under roots %s and %s", u.GetKind(), u.GetName(), first, o.Root)
		}
		held[id] = o.Root
		if i > 0 && compareObjects(s.Objects[i-1], o) >= 0 {
			return invalid("objects are not sorted by root, apiVersion, kind and name, or %s %s repeats", u.GetKind(), u.GetName())
		}
	}
	return nil
}

// nonCanonicalNumber returns a number of v that is not an integer in its shortest form
// (-0, 1.0, 1e3, 01): one content, one encoding.
func nonCanonicalNumber(v any) (string, bool) {
	switch v := v.(type) {
	case json.Number:
		i, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil || strconv.FormatInt(i, 10) != string(v) {
			return string(v), true
		}
	case map[string]any:
		for _, e := range v {
			if n, ok := nonCanonicalNumber(e); ok {
				return n, true
			}
		}
	case []any:
		for _, e := range v {
			if n, ok := nonCanonicalNumber(e); ok {
				return n, true
			}
		}
	}
	return "", false
}

func compareObjects(a, b SnapshotObject) int {
	ua, ub := unstructured.Unstructured{Object: a.Manifest}, unstructured.Unstructured{Object: b.Manifest}
	return cmp.Or(cmp.Compare(a.Root, b.Root), cmp.Compare(ua.GetAPIVersion(), ub.GetAPIVersion()),
		cmp.Compare(ua.GetKind(), ub.GetKind()), cmp.Compare(ua.GetName(), ub.GetName()))
}

// referenceCycle returns a root on a cycle of references, or "".
func referenceCycle(roots map[string]SnapshotRoot) string {
	const (
		unseen = iota
		open
		done
	)
	state := map[string]int{}
	var visit func(string) string
	visit = func(n string) string {
		switch state[n] {
		case open:
			return n
		case done:
			return ""
		}
		state[n] = open
		for _, ref := range roots[n].RefersTo {
			if c := visit(ref); c != "" {
				return c
			}
		}
		state[n] = done
		return ""
	}
	names := make([]string, 0, len(roots))
	for n := range roots {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		if c := visit(n); c != "" {
			return c
		}
	}
	return ""
}

// ErrNoRoot is an object whose root has no OwnershipRoot object yet.
var ErrNoRoot = errors.New("the object's root has no ownership root object")

// OwnedBy sets root as the controller owner of obj, replacing any owner reference obj
// carried, so the object's first write already hangs from its root: the garbage collector
// removes it when the root is deleted, and the foreground deletion of the root waits for
// it. A root without a UID has not been created, and is ErrNoRoot.
func OwnedBy(obj *unstructured.Unstructured, root *loopruntimev1.OwnershipRoot) error {
	if root.UID == "" || root.Name == "" {
		return fmt.Errorf("%s %s: %w", obj.GetKind(), obj.GetName(), ErrNoRoot)
	}
	if obj.GetNamespace() != root.Namespace {
		return fmt.Errorf("%s %s in %q cannot hang from root %s in %q: %w", obj.GetKind(), obj.GetName(), obj.GetNamespace(), root.Name, root.Namespace, ErrForeignNamespace)
	}
	yes := true
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: loopruntimev1.GroupVersion.String(), Kind: "OwnershipRoot",
		Name: root.Name, UID: root.UID, Controller: &yes, BlockOwnerDeletion: &yes,
	}})
	return nil
}
