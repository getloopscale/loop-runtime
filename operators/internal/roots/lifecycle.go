// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots

import (
	"context"
	"fmt"
	"slices"
	"sort"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// Component is one root of a revision, as the revision declares it.
type Component struct {
	Name    string
	Content string
	GVR     schema.GroupVersionResource
	// RefersTo are the components of the same revision this one uses.
	RefersTo []string
}

func validRevision(revision int64) error {
	if revision <= 0 {
		return fmt.Errorf("roots: revision %d: revisions start at 1", revision)
	}
	return nil
}

// Prepare makes revision the candidate and picks a root for each of its components: a root
// of an earlier revision with the same component and content that is Retained with
// everything it references, or else a root of its own, named after the revision, in
// Preparing. It returns the snapshot (the root of each component) and the roots to create.
// Preparing the candidate again returns its snapshot and creates nothing new.
//
// The decision rests on the record alone, by a conditional update, never on the read of the
// release that asked for revision. A pass whose read the record moved past gets
// ErrPreparing while another revision is the candidate, or ErrPreparedBefore once revision
// was prepared or one at or after it confirmed, and so writes no root or object of revision.
func (s *Store) Prepare(ctx context.Context, environment string, generation, revision int64, components []Component) (map[string]string, []Root, error) {
	if err := validRevision(revision); err != nil {
		return nil, nil, err
	}
	var snapshot map[string]string
	var fresh []Root
	err := s.change(ctx, environment, func(b barrier.Record, r *Record) (bool, error) {
		snapshot, fresh = nil, nil
		if err := leading(b, generation); err != nil {
			return false, err
		}
		if r.Candidate == revision {
			snapshot = r.Snapshots[revision]
			for _, name := range snapshot {
				if root := r.Roots[name]; root.State == StatePreparing {
					fresh = append(fresh, root)
				}
			}
			return false, nil
		}
		if r.Candidate != 0 {
			return false, fmt.Errorf("%w: revision %d", ErrPreparing, r.Candidate)
		}
		if _, ok := r.Snapshots[revision]; ok || revision <= r.Confirmed {
			return false, fmt.Errorf("%w: revision %d, with revision %d confirmed", ErrPreparedBefore, revision, r.Confirmed)
		}
		snapshot = map[string]string{}
		for len(snapshot) < len(components) {
			progress := false
			for _, c := range components {
				if _, done := snapshot[c.Name]; done || !resolved(snapshot, c.RefersTo) {
					continue
				}
				progress = true
				if name, ok := r.reuse(c, revision); ok {
					snapshot[c.Name] = name
					continue
				}
				root := Root{
					Name: fmt.Sprintf("%s-r%d", c.Name, revision), Component: c.Name, Content: c.Content,
					Group: c.GVR.Group, Version: c.GVR.Version, Resource: c.GVR.Resource, State: StatePreparing,
					Revision: revision,
				}
				if _, taken := r.Roots[root.Name]; taken {
					return false, fmt.Errorf("roots: %s already exists", root.Name)
				}
				for _, ref := range c.RefersTo {
					root.Refs = append(root.Refs, snapshot[ref])
				}
				r.Roots[root.Name] = root
				snapshot[c.Name] = root.Name
				fresh = append(fresh, root)
			}
			if !progress {
				return false, fmt.Errorf("roots: the components of revision %d reference unknown components or each other in a cycle", revision)
			}
		}
		r.Candidate = revision
		r.Snapshots[revision] = snapshot
		return true, nil
	})
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(fresh, func(i, j int) bool { return fresh[i].Name < fresh[j].Name })
	return snapshot, fresh, nil
}

func resolved(snapshot map[string]string, refs []string) bool {
	for _, ref := range refs {
		if _, ok := snapshot[ref]; !ok {
			return false
		}
	}
	return true
}

// reuse picks a root of an earlier revision with the component's content that is Retained,
// with every root it references Retained too.
func (r Record) reuse(c Component, revision int64) (string, bool) {
	var names []string
	for name, root := range r.Roots {
		if root.Component == c.Name && root.Content == c.Content && root.GVR() == c.GVR && root.Revision < revision && r.reusable(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "", false
	}
	sort.Strings(names)
	return names[0], true
}

// Written records that a pass of revision, the confirmed or the candidate one, wrote every
// object of the roots of its snapshot: a root it reuses from an earlier revision references,
// from then on, the roots revision's components refer to. components are revision's, as
// Prepare got them.
func (s *Store) Written(ctx context.Context, environment string, generation, revision int64, components []Component) error {
	if err := validRevision(revision); err != nil {
		return err
	}
	return s.change(ctx, environment, func(b barrier.Record, r *Record) (bool, error) {
		if err := leading(b, generation); err != nil {
			return false, err
		}
		if revision != r.Confirmed && revision != r.Candidate {
			return false, fmt.Errorf("roots: revision %d is neither the confirmed (%d) nor the candidate (%d)", revision, r.Confirmed, r.Candidate)
		}
		snapshot := r.Snapshots[revision]
		changed := false
		for _, c := range components {
			name, ok := snapshot[c.Name]
			if !ok {
				return false, fmt.Errorf("roots: revision %d has no component %s", revision, c.Name)
			}
			refs := make([]string, 0, len(c.RefersTo))
			for _, ref := range c.RefersTo {
				target, ok := snapshot[ref]
				if !ok {
					return false, fmt.Errorf("roots: component %s of revision %d refers to %s, which it has not", c.Name, revision, ref)
				}
				refs = append(refs, target)
			}
			root := r.Roots[name]
			if root.WrittenBy() == revision && slices.Equal(root.Refs, refs) {
				continue
			}
			root.Refs = refs
			root.Written = 0
			if root.Revision != revision {
				root.Written = revision
			}
			r.Roots[name] = root
			changed = true
		}
		return changed, nil
	})
}

// Ready records the UID of the root object. A Preparing root becomes Retained. A Retiring
// root whose object was created before its UID reached the record keeps its state: the UID
// is what lets its deletion go ahead.
func (s *Store) Ready(ctx context.Context, environment, name string, uid types.UID) error {
	if uid == "" {
		return fmt.Errorf("roots: %s needs the UID of its object", name)
	}
	return s.change(ctx, environment, func(_ barrier.Record, r *Record) (bool, error) {
		root, ok := r.Roots[name]
		switch {
		case !ok:
			return false, fmt.Errorf("roots: no root %s", name)
		case root.UID == uid:
			return false, nil
		case root.UID != "":
			return false, fmt.Errorf("roots: %s has UID %s, not %s", name, root.UID, uid)
		case root.State == StatePreparing:
			root.State = StateRetained
		case root.State != StateRetiring:
			return false, fmt.Errorf("roots: %s is %s", name, root.State)
		}
		root.UID = uid
		r.Roots[name] = root
		return true, nil
	})
}

// Confirm records that the core confirmed the candidate revision: it becomes the confirmed
// one, and the record has no candidate.
func (s *Store) Confirm(ctx context.Context, environment string, generation, revision int64) error {
	if err := validRevision(revision); err != nil {
		return err
	}
	return s.change(ctx, environment, func(b barrier.Record, r *Record) (bool, error) {
		if err := leading(b, generation); err != nil {
			return false, err
		}
		if r.Candidate != revision {
			return false, fmt.Errorf("roots: revision %d is not the candidate (%d)", revision, r.Candidate)
		}
		for c, name := range r.Snapshots[revision] {
			if st := r.Roots[name].State; st != StateRetained {
				return false, fmt.Errorf("roots: the %s root %s of revision %d is %s", c, name, revision, st)
			}
		}
		r.Confirmed, r.Candidate = revision, 0
		return true, nil
	})
}

// Abandon drops the candidate revision: its roots are no longer protected by it.
func (s *Store) Abandon(ctx context.Context, environment string, generation, revision int64) error {
	if err := validRevision(revision); err != nil {
		return err
	}
	return s.change(ctx, environment, func(b barrier.Record, r *Record) (bool, error) {
		if err := leading(b, generation); err != nil {
			return false, err
		}
		if r.Candidate != revision {
			return false, fmt.Errorf("roots: revision %d is not the candidate (%d)", revision, r.Candidate)
		}
		r.Candidate = 0
		return true, nil
	})
}
