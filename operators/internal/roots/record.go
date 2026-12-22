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
// The record of an environment is a ConfigMap of the platform namespace; every write to it
// carries the resourceVersion it read.
package roots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
	// Refs are the roots this one uses, by name.
	Refs []string `json:"refs,omitempty"`
	// UID is the UID of the object, known once the root is ready.
	UID types.UID `json:"uid,omitempty"`
}

// GVR is the resource of the root object.
func (r Root) GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: r.Group, Version: r.Version, Resource: r.Resource}
}

// Record is the state of the roots of one environment.
type Record struct {
	// Namespace is the application namespace the roots live in.
	Namespace string `json:"namespace"`
	// Generation is the leader generation allowed to decide.
	Generation int64 `json:"generation"`
	// Confirmed is the revision the core confirmed, 0 before the first one.
	Confirmed int64 `json:"confirmed"`
	// Candidate is the revision being prepared or promoted, 0 when there is none.
	Candidate int64 `json:"candidate"`
	// Snapshots map each prepared revision to the root of each of its components.
	Snapshots map[int64]map[string]string `json:"snapshots"`
	Roots     map[string]Root             `json:"roots"`
	// version is the resourceVersion the record was read at: the version of the decision.
	version string
}

// Errors of the roots. Each one refuses what was asked and changes nothing.
var (
	// ErrStaleLeader: the caller's generation is not the record's.
	ErrStaleLeader = errors.New("the leader generation is not the current one")
	// ErrStaleDecision: the record changed between the read a decision was taken on and its
	// commit.
	ErrStaleDecision = errors.New("the record changed since the decision was taken")
	// ErrProtected: the root is used by the confirmed or the candidate revision, directly or
	// through the roots that reference it.
	ErrProtected = errors.New("the root is protected")
	// ErrNotRetirable: the root is not in a state retirement starts from, or a revision is
	// being prepared, or a write to the root is pending.
	ErrNotRetirable = errors.New("the root cannot be retired now")
	// ErrPreparing: another revision is being prepared.
	ErrPreparing = errors.New("another revision is being prepared")
	// ErrChanged: the root object changed since it was read; nothing was deleted.
	ErrChanged = errors.New("the root object changed since it was read")
)

const keyRecord = "record"

// Store keeps the records of the environments as ConfigMaps of one namespace. Reads go to the
// API server, never to a cache.
type Store struct {
	Client    client.Client
	Namespace string
}

// Name is the ConfigMap that holds the record of an environment.
func Name(environment string) string { return "roots-" + environment }

// Open creates the record of an environment whose roots live in namespace, for leader
// generation 1. An existing record is left as it is.
func (s *Store) Open(ctx context.Context, environment, namespace string) error {
	r := Record{Namespace: namespace, Generation: 1, Snapshots: map[int64]map[string]string{}, Roots: map[string]Root{}}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: Name(environment)},
		Data:       map[string]string{keyRecord: string(b)},
	}
	if err := s.Client.Create(ctx, cm); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("open the roots record of %s: %w", environment, err)
	}
	return nil
}

// Get reads the record of an environment.
func (s *Store) Get(ctx context.Context, environment string) (Record, error) {
	cm := &corev1.ConfigMap{}
	if err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: Name(environment)}, cm); err != nil {
		return Record{}, fmt.Errorf("read the roots record of %s: %w", environment, err)
	}
	var r Record
	if err := json.Unmarshal([]byte(cm.Data[keyRecord]), &r); err != nil {
		return Record{}, fmt.Errorf("roots record %s: %w", cm.Name, err)
	}
	if r.Snapshots == nil {
		r.Snapshots = map[int64]map[string]string{}
	}
	if r.Roots == nil {
		r.Roots = map[string]Root{}
	}
	r.version = cm.ResourceVersion
	return r, nil
}

// write stores r on condition that the record is still at the version r was read at. A
// conflict returns an error apierrors.IsConflict recognizes.
func (s *Store) write(ctx context.Context, environment string, r Record) error {
	if r.version == "" {
		return errors.New("roots: a record is written only after it was read")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: Name(environment), ResourceVersion: r.version},
		Data:       map[string]string{keyRecord: string(b)},
	}
	return s.Client.Update(ctx, cm)
}

// change reads the record, lets decide compute the next one from it, and writes it on
// condition that nothing changed since the read. On a conflict it reads and decides again.
func (s *Store) change(ctx context.Context, environment string, decide func(*Record) (bool, error)) error {
	for {
		r, err := s.Get(ctx, environment)
		if err != nil {
			return err
		}
		write, err := decide(&r)
		if err != nil || !write {
			return err
		}
		err = s.write(ctx, environment, r)
		if apierrors.IsConflict(err) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("write the roots record of %s: %w", environment, err)
		}
		return nil
	}
}

// clone returns a deep copy of r, at the same version.
func (r Record) clone() Record {
	c := r
	c.Snapshots = make(map[int64]map[string]string, len(r.Snapshots))
	for rev, s := range r.Snapshots {
		m := make(map[string]string, len(s))
		for k, v := range s {
			m[k] = v
		}
		c.Snapshots[rev] = m
	}
	c.Roots = make(map[string]Root, len(r.Roots))
	for n, root := range r.Roots {
		root.Refs = append([]string(nil), root.Refs...)
		c.Roots[n] = root
	}
	return c
}

// Protected returns the roots the record protects: those of the confirmed and the candidate
// revision, and every root a protected root references, to the end of the chain.
func (r Record) Protected() map[string]bool {
	protected := map[string]bool{}
	var queue []string
	for _, rev := range []int64{r.Confirmed, r.Candidate} {
		for _, name := range r.Snapshots[rev] {
			if !protected[name] {
				protected[name] = true
				queue = append(queue, name)
			}
		}
	}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		for _, ref := range r.Roots[name].Refs {
			if !protected[ref] {
				protected[ref] = true
				queue = append(queue, ref)
			}
		}
	}
	return protected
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
