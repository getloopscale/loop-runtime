// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots

import (
	"context"
	"fmt"
	"maps"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// Plan is a decision to retire a root, with the record it was taken on. Only PlanRetire makes
// one, and nothing in it can be changed.
type Plan struct {
	environment string
	root        string
	record      barrier.Record
}

// Root is the root the plan retires.
func (p Plan) Root() string { return p.root }

// PlanRetire decides to retire a root, on one read of the environment's record: the
// environment must be open and the caller its current generation, no revision may be in
// preparation, every root of the confirmed revision must be written by it last (Store.Written),
// the root must be Preparing or Retained, unprotected, without a write pending at
// the barrier, and, when the store has a Drained check, drained of routes with no write of its
// namespace pending.
func (s *Store) PlanRetire(ctx context.Context, environment string, generation int64, name string) (Plan, error) {
	b, err := s.Writes.Get(ctx, environment)
	if err != nil {
		return Plan{}, err
	}
	if err := leading(b, generation); err != nil {
		return Plan{}, err
	}
	r, err := get(b)
	if err != nil {
		return Plan{}, err
	}
	root, ok := r.Roots[name]
	if !ok {
		return Plan{}, fmt.Errorf("roots: no root %s", name)
	}
	if root.State != StatePreparing && root.State != StateRetained {
		return Plan{}, fmt.Errorf("%w: %s is %s", ErrNotRetirable, name, root.State)
	}
	if r.Candidate != 0 {
		return Plan{}, fmt.Errorf("%w: revision %d is being prepared", ErrNotRetirable, r.Candidate)
	}
	// The references of a root a revision reuses are those of the revision that wrote it
	// last: until the confirmed revision wrote every root of its own again, one may still
	// lead to a root no protected revision names.
	if other, by := r.unwritten(); other != "" {
		return Plan{}, fmt.Errorf("%w: root %s of the confirmed revision %d was last written by revision %d", ErrNotRetirable, other, r.Confirmed, by)
	}
	if r.Protected()[name] {
		return Plan{}, fmt.Errorf("%w: %s", ErrProtected, name)
	}
	for _, a := range b.Pending {
		if a.Namespace == r.Namespace && a.Name == name && a.Group == root.Group && a.Resource == root.Resource {
			return Plan{}, fmt.Errorf("%w: write %s to %s is pending", ErrNotRetirable, a.ID, name)
		}
	}
	// A write admitted to add a dependent to the root (cert-manager renewing the Secret of a
	// Certificate) may still be stored: the root is not retired until it ends.
	if a, ok := dependentPending(b, r.Namespace, root); ok {
		return Plan{}, fmt.Errorf("%w: write %s of dependent %s/%s of %s is pending", ErrNotRetirable, a.ID, a.Resource, a.Name, name)
	}
	// Drained reads the routes and the routers, outside the record. A write of the namespace
	// admitted before the record was read may still be stored after that read, and route to
	// the root: Drained is asked only once none is pending. A write admitted after the read,
	// and a revision that takes the root back, change the record, which CommitRetire refuses.
	routable := root.Group == "" && root.Resource == "services"
	if routable && s.Drained == nil {
		return Plan{}, fmt.Errorf("%w: %s is a Service and the store has no route check to tell that nothing routes to it", ErrNotRetirable, name)
	}
	if s.Drained != nil {
		for _, a := range b.Pending {
			if a.Namespace == r.Namespace {
				return Plan{}, fmt.Errorf("%w: write %s to %s/%s is pending in the namespace of %s, and may route to it", ErrNotRetirable, a.ID, a.Resource, a.Name, name)
			}
		}
		if err := s.Drained(ctx, r.Namespace, root); err != nil {
			return Plan{}, fmt.Errorf("%w: %s is still routed: %w", ErrNotRetirable, name, err)
		}
	}
	return Plan{environment: environment, root: name, record: b}, nil
}

// CommitRetire writes the decision: the root becomes Retiring, on condition that the record
// is still the one the plan read. Any change since refuses it: an admission at the barrier,
// a takeover, a close, a preparation.
func (s *Store) CommitRetire(ctx context.Context, p Plan) error {
	if p.root == "" {
		return fmt.Errorf("roots: a plan comes from PlanRetire")
	}
	r, err := get(p.record)
	if err != nil {
		return err
	}
	root := r.Roots[p.root]
	root.State = StateRetiring
	r.Roots[p.root] = root
	extra := maps.Clone(p.record.Extra)
	if err := put(extra, r); err != nil {
		return err
	}
	err = s.Writes.CommitExtra(ctx, p.environment, p.record, extra)
	if apierrors.IsConflict(err) {
		return fmt.Errorf("%w: retirement of %s", ErrStaleDecision, p.root)
	}
	if err != nil {
		return fmt.Errorf("commit the retirement of %s: %w", p.root, err)
	}
	return nil
}

// Dependents finds the objects of a namespace that name an owner in their owner references,
// listing the recorded resources too. barrier.Verifier implements it with a complete listing
// of the namespace.
type Dependents interface {
	Owned(ctx context.Context, namespace string, owner barrier.Owner, recorded []schema.GroupVersionResource) ([]string, error)
}

// Deleter deletes retiring roots.
type Deleter struct {
	Store      *Store
	Dynamic    dynamic.Interface
	Dependents Dependents
}

// Delete moves a retiring root towards Gone and returns the state it reached. It lists the
// root's name at the root's exact resource. A listing that succeeded empty, or found an
// object with another UID than the root's, means the root object is gone, and the other
// object is left alone; the root is Gone once no object names it as owner either. A
// collection the API does not serve proves nothing (ErrUnknown). Otherwise the object is
// deleted on condition of the UID and resourceVersion read, in the foreground. A delete
// refused by its preconditions returns ErrChanged; calling again reads again.
//
// Every state Delete records is a decision on the record it read first: it is written on
// condition that the record is still at that version, and a change in between (a UID
// recorded, a write admitted) returns ErrStaleDecision without writing; a DELETE already sent
// stands, and the next call lists again.
func (d *Deleter) Delete(ctx context.Context, environment, name string) (State, error) {
	b, err := d.Store.Writes.Get(ctx, environment)
	if err != nil {
		return "", err
	}
	r, err := get(b)
	if err != nil {
		return "", err
	}
	root, ok := r.Roots[name]
	if !ok {
		return "", fmt.Errorf("roots: no root %s", name)
	}
	switch root.State {
	case StateGone:
		return StateGone, nil
	case StateRetiring, StateTerminating:
	default:
		return root.State, fmt.Errorf("%w: %s is %s", ErrNotRetirable, name, root.State)
	}
	objects := d.Dynamic.Resource(root.GVR()).Namespace(r.Namespace)
	list, err := objects.List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", name).String()})
	if apierrors.IsNotFound(err) {
		return root.State, fmt.Errorf("%w: the listing of %s answered 404", ErrUnknown, root.GVR())
	}
	if err != nil {
		return root.State, fmt.Errorf("list the root %s: %w", name, err)
	}
	if len(list.Items) > 1 || list.GetContinue() != "" {
		return root.State, fmt.Errorf("%w: the listing of %s by name is not one page of at most one object", ErrUnknown, name)
	}
	if len(list.Items) == 0 || list.Items[0].GetUID() != root.UID && root.UID != "" {
		return d.gone(ctx, environment, b, r, root)
	}
	obj := list.Items[0]
	if root.UID == "" {
		return root.State, fmt.Errorf("%w: %s has an object but no recorded UID; it is never deleted by name", ErrUnknown, name)
	}
	if obj.GetDeletionTimestamp() != nil {
		return d.mark(ctx, environment, b, r, name, StateTerminating)
	}
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	foreground := metav1.DeletePropagationForeground
	err = objects.Delete(ctx, name, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &rv},
		PropagationPolicy: &foreground,
	})
	if apierrors.IsConflict(err) {
		return root.State, fmt.Errorf("%w: %s: %w", ErrChanged, name, err)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return root.State, fmt.Errorf("delete the root %s: %w", name, err)
	}
	// A 404 to the DELETE proves nothing either: the next call lists again.
	return d.mark(ctx, environment, b, r, name, StateTerminating)
}

// gone records a root whose object is gone as Gone once nothing names it as owner; until then
// it stays Terminating. A root without a recorded UID is looked up by group and name. A write
// pending in the namespace on the record read may store a dependent after the listing without
// changing the record, so the root stays Terminating until the barrier has none; a write
// admitted after the read changes the record and refuses the decision.
func (d *Deleter) gone(ctx context.Context, environment string, b barrier.Record, r Record, root Root) (State, error) {
	for _, a := range b.Pending {
		if a.Namespace == r.Namespace {
			return d.mark(ctx, environment, b, r, root.Name, StateTerminating)
		}
	}
	owner := barrier.Owner{UID: root.UID, Group: root.Group, Name: root.Name}
	owned, err := d.Dependents.Owned(ctx, r.Namespace, owner, b.GVRs())
	if err != nil {
		return root.State, fmt.Errorf("the dependents of %s: %w", root.Name, err)
	}
	if len(owned) > 0 {
		return d.mark(ctx, environment, b, r, root.Name, StateTerminating)
	}
	return d.mark(ctx, environment, b, r, root.Name, StateGone)
}

// mark records the state of a root decided on b, on condition that the record is still at
// b's version.
func (d *Deleter) mark(ctx context.Context, environment string, b barrier.Record, r Record, name string, state State) (State, error) {
	root := r.Roots[name]
	if root.State == state {
		return state, nil
	}
	root.State = state
	r.Roots[name] = root
	extra := maps.Clone(b.Extra)
	if err := put(extra, r); err != nil {
		return "", err
	}
	err := d.Store.Writes.CommitExtra(ctx, environment, b, extra)
	if apierrors.IsConflict(err) {
		return "", fmt.Errorf("%w: the record of %s changed while %s was decided %s", ErrStaleDecision, environment, name, state)
	}
	if err != nil {
		return "", err
	}
	return state, nil
}
