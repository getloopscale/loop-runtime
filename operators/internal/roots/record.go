// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package roots keeps the roots of an environment's revisions: the objects the operator
// creates for a revision, and that everything else the revision runs hangs from by owner
// reference.
//
// A root lives through Preparing (created for a candidate revision), Retained (ready, and
// kept while anything may use it), Retiring (decided for deletion), Terminating (deleted in
// the foreground, its dependents going first) and Gone. A new revision reuses a root of the
// same content only while that root and everything it references are Retained; otherwise it
// gets a root of its own, so a root never goes back from Retiring to use. A root is protected
// while the confirmed or the candidate revision uses it, and so is everything a protected
// root references, transitively. Only an unprotected root is retired, by a decision the
// current leader writes on condition that the record did not change since the read that
// justified it. The root is deleted with the UID it was created with and the
// resourceVersion that was read.
//
// The roots live in the environment's barrier record (package barrier), whose every write
// carries the resourceVersion it read.
package roots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// State is where a root is in its lifecycle.
type State string

const (
	StatePreparing   State = "Preparing"
	StateRetained    State = "Retained"
	StateRetiring    State = "Retiring"
	StateTerminating State = "Terminating"
	StateGone        State = "Gone"
)

// Root is one root object of the environment, in the environment's application namespace.
type Root struct {
	Name      string `json:"name"`
	Component string `json:"component"`
	// Content is the digest of what the root runs: two roots of a component with the same
	// content are interchangeable.
	Content  string `json:"content"`
	Group    string `json:"group"`
	Version  string `json:"version"`
	Resource string `json:"resource"`
	State    State  `json:"state"`
	// Refs are the roots this one's objects use, by name: those of the revision that last
	// wrote them (Written).
	Refs []string `json:"refs,omitempty"`
	// UID is the UID of the object, known once the root is ready.
	UID types.UID `json:"uid,omitempty"`
	// Revision is the revision the root was created for.
	Revision int64 `json:"revision"`
	// Written is the revision whose pass last wrote every object of the root, when it is not
	// Revision: a revision that reuses the root writes its objects again, with the references
	// of its own content (Store.Written).
	Written int64 `json:"written,omitempty"`
}

// WrittenBy is the revision whose pass last wrote the root's objects.
func (r Root) WrittenBy() int64 {
	if r.Written != 0 {
		return r.Written
	}
	return r.Revision
}

// GVR is the resource of the root object.
func (r Root) GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: r.Group, Version: r.Version, Resource: r.Resource}
}

// Record is the state of the roots of one environment.
type Record struct {
	// Namespace is the application namespace the roots live in.
	Namespace string `json:"namespace"`
	// Confirmed is the revision the core confirmed, 0 before the first one.
	Confirmed int64 `json:"confirmed"`
	// Candidate is the revision being prepared or promoted, 0 when there is none.
	Candidate int64 `json:"candidate"`
	// Snapshots map each prepared revision to the root of each of its components.
	Snapshots map[int64]map[string]string `json:"snapshots"`
	Roots     map[string]Root             `json:"roots"`
}

// Errors of the roots. Each one refuses what was asked and changes nothing.
var (
	// ErrStaleLeader: the caller's generation is not the record's, or the environment is not
	// open.
	ErrStaleLeader = errors.New("the leader generation is not the current one")
	// ErrStaleDecision: the record changed between the read a decision was taken on and its
	// commit.
	ErrStaleDecision = errors.New("the record changed since the decision was taken")
	// ErrProtected: the root is one of the confirmed or the candidate revision.
	ErrProtected = errors.New("the root is protected")
	// ErrNotRetirable: the root is not in a state retirement starts from, or a revision is
	// being prepared, or a write to the root is pending.
	ErrNotRetirable = errors.New("the root cannot be retired now")
	// ErrOwnerNotLive: a write names as its owner a root that is not Preparing or Retained.
	ErrOwnerNotLive = errors.New("the write adds a dependent to a root that is not live")
	// ErrRouteNotLive: a write of a route leads to a root that is not Preparing or Retained,
	// or to a Service the barrier cannot check.
	ErrRouteNotLive = errors.New("the write routes to a root that is not live")
	// ErrPreparing: another revision is being prepared.
	ErrPreparing = errors.New("another revision is being prepared")
	// ErrPreparedBefore: the revision was prepared before, or one at or after it is
	// confirmed. A pass decided on a read of the release that the record moved past gets it,
	// and writes no root or object of the revision.
	ErrPreparedBefore = errors.New("the revision was prepared before")
	// ErrChanged: the root object changed since it was read; nothing was deleted.
	ErrChanged = errors.New("the root object changed since it was read")
	// ErrUnknown: the root object can be neither found nor proven absent.
	ErrUnknown = errors.New("the root object can be neither found nor proven absent")
)

// keyRoots is the key of the barrier record that holds the roots.
const keyRoots = "roots"

// Store keeps the roots of each environment in the environment's barrier record, so a
// decision on the roots and an admission at the barrier change one version: an admission,
// a takeover or a close between a decision's read and its commit refuses the commit.
type Store struct {
	Writes *barrier.Store
	// Drained, when set, tells whether anything still routes to a root of namespace (a router
	// replica that installs it); PlanRetire refuses a root it does not answer nil for.
	Drained func(ctx context.Context, namespace string, root Root) error
}

// Open adds the roots, living in namespace, to the barrier record of an environment. Roots
// already there are left as they are.
func (s *Store) Open(ctx context.Context, environment, namespace string) error {
	return s.Writes.ChangeExtra(ctx, environment, func(b barrier.Record, extra map[string]string) (bool, error) {
		// The roots are created through the barrier, which admits writes only in the
		// namespaces on record: a namespace outside them would never be proven empty.
		if !slices.Contains(b.Namespaces, namespace) {
			return false, fmt.Errorf("%w: %q is not a namespace of %s", barrier.ErrOutsideEnvironment, namespace, environment)
		}
		if _, ok := extra[keyRoots]; ok {
			return false, nil
		}
		return true, put(extra, Record{Namespace: namespace, Snapshots: map[int64]map[string]string{}, Roots: map[string]Root{}})
	})
}

// Get reads the roots of an environment.
func (s *Store) Get(ctx context.Context, environment string) (Record, error) {
	b, err := s.Writes.Get(ctx, environment)
	if err != nil {
		return Record{}, err
	}
	return get(b)
}

// Lookup reads the roots of an environment, and says false with no error when the
// environment has no record yet or its record holds no roots: nothing was prepared.
func (s *Store) Lookup(ctx context.Context, environment string) (Record, bool, error) {
	b, err := s.Writes.Get(ctx, environment)
	if apierrors.IsNotFound(err) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	if _, ok := b.Extra[keyRoots]; !ok {
		return Record{}, false, nil
	}
	r, err := get(b)
	return r, err == nil, err
}

func get(b barrier.Record) (Record, error) {
	v, ok := b.Extra[keyRoots]
	if !ok {
		return Record{}, errors.New("roots: the environment's record holds no roots; open them first")
	}
	var r Record
	if err := json.Unmarshal([]byte(v), &r); err != nil {
		return Record{}, fmt.Errorf("roots: %w", err)
	}
	if r.Snapshots == nil {
		r.Snapshots = map[int64]map[string]string{}
	}
	if r.Roots == nil {
		r.Roots = map[string]Root{}
	}
	return r, nil
}

func put(extra map[string]string, r Record) error {
	v, err := json.Marshal(r)
	if err != nil {
		return err
	}
	extra[keyRoots] = string(v)
	return nil
}

// change reads the record, lets decide compute the next roots from it, and writes them on
// condition that nothing changed since the read; on a conflict it reads and decides again.
// decide sees the barrier part of the record read-only.
func (s *Store) change(ctx context.Context, environment string, decide func(barrier.Record, *Record) (bool, error)) error {
	return s.Writes.ChangeExtra(ctx, environment, func(b barrier.Record, extra map[string]string) (bool, error) {
		r, err := get(b)
		if err != nil {
			return false, err
		}
		write, err := decide(b, &r)
		if err != nil || !write {
			return false, err
		}
		return true, put(extra, r)
	})
}

// leading refuses a decision of another generation than the record's, or on an environment
// that is not open.
func leading(b barrier.Record, generation int64) error {
	if b.Generation != generation || b.Phase != barrier.PhaseOpen {
		return fmt.Errorf("%w: generation %d on a record of generation %d, %s", ErrStaleLeader, generation, b.Generation, b.Phase)
	}
	return nil
}

// Protected returns the roots the record protects: those of the confirmed and the candidate
// revision. A root they reference is one of theirs once the confirmed revision wrote again
// every root it reuses (PlanRetire waits for that, Store.Written records it): the references
// a root had when an earlier revision created it say nothing of what its objects use now
// (GContentProtect and GRewriteFirst of formal/delivery/ApplyDesign.tla).
func (r Record) Protected() map[string]bool {
	protected := map[string]bool{}
	for _, rev := range []int64{r.Confirmed, r.Candidate} {
		for _, name := range r.Snapshots[rev] {
			protected[name] = true
		}
	}
	return protected
}

// unwritten returns a root of the confirmed revision whose objects another revision wrote
// last, and that revision, or "" once the confirmed revision wrote every root of its own.
func (r Record) unwritten() (string, int64) {
	if r.Confirmed == 0 {
		return "", 0
	}
	names := make([]string, 0, len(r.Snapshots[r.Confirmed]))
	for _, name := range r.Snapshots[r.Confirmed] {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if by := r.Roots[name].WrittenBy(); by != r.Confirmed {
			return name, by
		}
	}
	return "", 0
}

// reusable reports whether name and everything it references, transitively, are Retained.
func (r Record) reusable(name string) bool {
	seen := map[string]bool{}
	queue := []string{name}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		root, ok := r.Roots[n]
		if !ok || root.State != StateRetained {
			return false
		}
		queue = append(queue, root.Refs...)
	}
	return true
}

// Names returns the names of the roots in a state, sorted.
func (r Record) Names(state State) []string {
	var names []string
	for n, root := range r.Roots {
		if root.State == state {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}
