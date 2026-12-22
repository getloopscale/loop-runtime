// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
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
// preparation, the root must be Preparing or Retained, unprotected, and without a write
// pending at the barrier.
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
	if r.Protected()[name] {
		return Plan{}, fmt.Errorf("%w: %s", ErrProtected, name)
	}
	for _, a := range b.Pending {
		if a.Namespace == r.Namespace && a.Name == name && a.Group == root.Group && a.Resource == root.Resource {
			return Plan{}, fmt.Errorf("%w: write %s to %s is pending", ErrNotRetirable, a.ID, name)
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
	b := p.record
	b.Extra = map[string]string{}
	for k, v := range p.record.Extra {
		b.Extra[k] = v
	}
	r, err := get(b)
	if err != nil {
		return err
	}
	root := r.Roots[p.root]
	root.State = StateRetiring
	r.Roots[p.root] = root
	if err := put(&b, r); err != nil {
		return err
	}
	err = s.Writes.Commit(ctx, p.environment, b)
	if apierrors.IsConflict(err) {
		return fmt.Errorf("%w: retirement of %s", ErrStaleDecision, p.root)
	}
	if err != nil {
		return fmt.Errorf("commit the retirement of %s: %w", p.root, err)
	}
	return nil
}

// Dependents finds the objects of a namespace that name an owner in their owner references.
// exclusion.Verifier implements it with a complete listing of the namespace.
type Dependents interface {
	Owned(ctx context.Context, namespace string, owner types.UID) ([]string, error)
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
func (d *Deleter) Delete(ctx context.Context, environment, name string) (State, error) {
	r, err := d.Store.Get(ctx, environment)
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
		return d.gone(ctx, environment, r.Namespace, root)
	}
	obj := list.Items[0]
	if root.UID == "" {
		return root.State, fmt.Errorf("%w: %s has an object but no recorded UID; it is never deleted by name", ErrUnknown, name)
	}
	if obj.GetDeletionTimestamp() != nil {
		return d.mark(ctx, environment, name, StateTerminating)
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
	return d.mark(ctx, environment, name, StateTerminating)
}

// gone records a root whose object is gone as Gone once nothing names it as owner; until then
// it stays Terminating.
func (d *Deleter) gone(ctx context.Context, environment, namespace string, root Root) (State, error) {
	if root.UID != "" {
		owned, err := d.Dependents.Owned(ctx, namespace, root.UID)
		if err != nil {
			return root.State, fmt.Errorf("the dependents of %s: %w", root.Name, err)
		}
		if len(owned) > 0 {
			return d.mark(ctx, environment, root.Name, StateTerminating)
		}
	}
	return d.mark(ctx, environment, root.Name, StateGone)
}

func (d *Deleter) mark(ctx context.Context, environment, name string, state State) (State, error) {
	err := d.Store.change(ctx, environment, func(_ barrier.Record, r *Record) (bool, error) {
		root := r.Roots[name]
		if root.State == state {
			return false, nil
		}
		if root.State != StateRetiring && root.State != StateTerminating {
			return false, fmt.Errorf("roots: %s is %s", name, root.State)
		}
		root.State = state
		r.Roots[name] = root
		return true, nil
	})
	if err != nil {
		return "", err
	}
	return state, nil
}
