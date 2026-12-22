// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// PendingWrites reads the writes of an environment admitted by the barrier and not yet
// resolved. barrier.Store implements it.
type PendingWrites interface {
	Get(ctx context.Context, environment string) (barrier.Record, error)
}

// Plan is a decision to retire a root, with the record it was taken on.
type Plan struct {
	Environment string
	Root        string
	record      Record
}

// PlanRetire decides to retire a root, on a read of the record: the caller must be the
// current leader generation, no revision may be in preparation, the root must be Preparing or
// Retained, unprotected, and without a write pending at the barrier.
func (s *Store) PlanRetire(ctx context.Context, environment string, generation int64, name string, writes PendingWrites) (Plan, error) {
	r, err := s.Get(ctx, environment)
	if err != nil {
		return Plan{}, err
	}
	if r.Generation != generation {
		return Plan{}, fmt.Errorf("%w: %d, current %d", ErrStaleLeader, generation, r.Generation)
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
	b, err := writes.Get(ctx, environment)
	if err != nil {
		return Plan{}, err
	}
	for _, a := range b.Pending {
		if a.Namespace == r.Namespace && a.Name == name && a.Group == root.Group && a.Resource == root.Resource {
			return Plan{}, fmt.Errorf("%w: write %s to %s is pending", ErrNotRetirable, a.ID, name)
		}
	}
	return Plan{Environment: environment, Root: name, record: r}, nil
}

// CommitRetire writes the decision: the root becomes Retiring, on condition that the record
// is still the one the plan read. Any change since, a takeover included, refuses it.
func (s *Store) CommitRetire(ctx context.Context, p Plan) error {
	r := p.record.clone()
	root := r.Roots[p.Root]
	root.State = StateRetiring
	r.Roots[p.Root] = root
	err := s.write(ctx, p.Environment, r)
	if apierrors.IsConflict(err) {
		return fmt.Errorf("%w: retirement of %s", ErrStaleDecision, p.Root)
	}
	if err != nil {
		return fmt.Errorf("commit the retirement of %s: %w", p.Root, err)
	}
	return nil
}

// Deleter deletes retiring roots.
type Deleter struct {
	Store   *Store
	Dynamic dynamic.Interface
}

// Delete moves a retiring root towards Gone and returns the state it reached. It reads the
// object of the root's name: an object that is missing, or that carries another UID than the
// root's, means the root is Gone, and the other object is left alone. Otherwise it deletes the
// object on condition of the UID and resourceVersion it read, in the foreground, so the root
// stays Terminating until the garbage collector removed its dependents and the object is
// gone. A delete refused by its preconditions returns ErrChanged; calling again reads again.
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
	obj, err := objects.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return d.mark(ctx, environment, name, StateGone)
	}
	if err != nil {
		return root.State, fmt.Errorf("read the root %s: %w", name, err)
	}
	if root.UID == "" {
		return root.State, fmt.Errorf("roots: %s has an object but no recorded UID; it is never deleted by name", name)
	}
	if obj.GetUID() != root.UID {
		return d.mark(ctx, environment, name, StateGone)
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
	if apierrors.IsNotFound(err) {
		return d.mark(ctx, environment, name, StateGone)
	}
	if err != nil {
		return root.State, fmt.Errorf("delete the root %s: %w", name, err)
	}
	return d.mark(ctx, environment, name, StateTerminating)
}

func (d *Deleter) mark(ctx context.Context, environment, name string, state State) (State, error) {
	err := d.Store.change(ctx, environment, func(r *Record) (bool, error) {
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
