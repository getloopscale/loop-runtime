// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots

import (
	"context"
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// Component is one root of a revision, as the revision declares it.
type Component struct {
	Name    string
	Content string
	GVR     schema.GroupVersionResource
	// RefersTo are the components of the same revision this one uses.
	RefersTo []string
}

// Prepare makes revision the candidate and picks a root for each of its components: a root of
// the same component and content that is Retained with everything it references, or else a
// root of its own, named after the revision, in Preparing. It returns the snapshot (the root
// of each component) and the roots to create. Preparing the candidate again returns its
// snapshot and creates nothing new.
func (s *Store) Prepare(ctx context.Context, environment string, generation, revision int64, components []Component) (map[string]string, []Root, error) {
	var snapshot map[string]string
	var fresh []Root
	err := s.change(ctx, environment, func(r *Record) (bool, error) {
		snapshot, fresh = nil, nil
		if r.Generation != generation {
			return false, fmt.Errorf("%w: %d, current %d", ErrStaleLeader, generation, r.Generation)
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
			return false, fmt.Errorf("roots: revision %d was prepared before", revision)
		}
		snapshot = map[string]string{}
		for len(snapshot) < len(components) {
			progress := false
			for _, c := range components {
				if _, done := snapshot[c.Name]; done || !resolved(snapshot, c.RefersTo) {
					continue
				}
				progress = true
				if name, ok := r.reuse(c); ok {
					snapshot[c.Name] = name
					continue
				}
				root := Root{
					Name: fmt.Sprintf("%s-r%d", c.Name, revision), Component: c.Name, Content: c.Content,
					Group: c.GVR.Group, Version: c.GVR.Version, Resource: c.GVR.Resource, State: StatePreparing,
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

// reuse picks a root of the component's content that is Retained, with every root it
// references Retained too.
func (r Record) reuse(c Component) (string, bool) {
	var names []string
	for name, root := range r.Roots {
		if root.Component == c.Name && root.Content == c.Content && root.GVR() == c.GVR && r.reusable(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "", false
	}
	sort.Strings(names)
	return names[0], true
}

// Ready records that the root object exists with uid: the root moves from Preparing to
// Retained.
func (s *Store) Ready(ctx context.Context, environment, name string, uid types.UID) error {
	if uid == "" {
		return fmt.Errorf("roots: %s needs the UID of its object", name)
	}
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		root, ok := r.Roots[name]
		switch {
		case !ok:
			return false, fmt.Errorf("roots: no root %s", name)
		case root.State == StateRetained && root.UID == uid:
			return false, nil
		case root.State != StatePreparing:
			return false, fmt.Errorf("roots: %s is %s, not %s", name, root.State, StatePreparing)
		}
		root.State, root.UID = StateRetained, uid
		r.Roots[name] = root
		return true, nil
	})
}

// Confirm records that the core confirmed the candidate revision: it becomes the confirmed
// one, and the record has no candidate.
func (s *Store) Confirm(ctx context.Context, environment string, generation, revision int64) error {
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if r.Generation != generation {
			return false, fmt.Errorf("%w: %d, current %d", ErrStaleLeader, generation, r.Generation)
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
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if r.Generation != generation {
			return false, fmt.Errorf("%w: %d, current %d", ErrStaleLeader, generation, r.Generation)
		}
		if r.Candidate != revision {
			return false, fmt.Errorf("roots: revision %d is not the candidate (%d)", revision, r.Candidate)
		}
		r.Candidate = 0
		return true, nil
	})
}

// Takeover makes generation the leader generation of the environment. Every decision read
// before it fails to commit.
func (s *Store) Takeover(ctx context.Context, environment string, generation int64) error {
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if generation <= r.Generation {
			return false, fmt.Errorf("roots: generation %d is not after %d", generation, r.Generation)
		}
		r.Generation = generation
		return true, nil
	})
}
