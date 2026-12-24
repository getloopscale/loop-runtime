// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// primitiveSequenceDriver stands in for releaseapply's Effects, which no code implements yet:
// it composes the pieces already merged (the roots' lifecycle, OwnershipRoot, the barrier's
// Writer with its field handoff, the roots' Deleter) in the order of §6.2, one decision per
// step, each read again from the API server. It exists only to prove the release sequence
// oracle, its generator and its fault injector. Passing with it does not meet the phase 4
// criterion: that needs the same tests against releaseapply.Reconciler with the real Effects,
// and the change that brings them removes this file
// (releaseprop.TestPrimitiveDriverLeavesWithTheRealEffects fails until it does).
type primitiveSequenceDriver struct {
	env, ns  string
	identity loopruntimev1.EnvironmentIdentity
	release  types.UID
	writes   *barrier.Store
	w        *barrier.Writer
	rs       *roots.Store
	del      *roots.Deleter
	reader   client.Client
	dyn      dynamic.Interface
}

var ownershipRoots = schema.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: loopruntimev1.GroupVersion.Version, Resource: "ownershiproots"}

// newPrimitiveSequenceDriver is one operator process, all of whose requests go through cfg.
func newPrimitiveSequenceDriver(cfg *rest.Config, env, ns string, identity loopruntimev1.EnvironmentIdentity, release types.UID) (*primitiveSequenceDriver, error) {
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	d, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	writes := &barrier.Store{Client: c, Namespace: platformNamespace, Exempt: barrier.ExemptNamespaces(platformNamespace)}
	rs := &roots.Store{Writes: writes}
	return &primitiveSequenceDriver{
		env: env, ns: ns, identity: identity, release: release, writes: writes,
		w:      &barrier.Writer{Client: c, Dynamic: d, Record: writes, Environment: env, Generation: 1, Audit: auditLog},
		rs:     rs,
		del:    &roots.Deleter{Store: rs, Dynamic: d, Dependents: &barrier.Verifier{Client: c, Discovery: disco, Dynamic: d}},
		reader: c, dyn: d,
	}, nil
}

// errWaiting is a step that changed nothing because the cell has not caught up yet: a root
// whose dependents the garbage collector is still deleting.
var errWaiting = errors.New("waiting for the garbage collector")

// errForeignObject is an object of the snapshot whose name an object that is not the
// root's already holds: the release cannot be applied without adopting it.
var errForeignObject = errors.New("an object that is not the root's holds the name")

// errRootWithoutUID is a root stored in the cell whose UID the roots' record never got: it can
// be neither adopted nor deleted by name, so no later step gets past it.
var errRootWithoutUID = errors.New("the root exists, and the record holds no UID for it")

// step takes one decision towards revision rev of snapshot s and reports whether the
// environment settled on it: the revision confirmed or abandoned, every root it does not use
// gone, nothing pending at the barrier.
func (d *primitiveSequenceDriver) step(ctx context.Context, rev int64, s celldelivery.Snapshot) (bool, error) {
	b, err := d.writes.Get(ctx, d.env)
	if err != nil {
		return false, err
	}
	r, err := d.rs.Get(ctx, d.env)
	if err != nil {
		return false, err
	}
	// A root CREATE whose answer never arrived: the barrier recorded the UID the API server
	// gave it at admission, and only the object this CREATE stored carries it. The UID goes
	// on the roots' record before the attempt is resolved, or it would be lost.
	for _, id := range b.PendingIDs() {
		a := b.Pending[id]
		root, ok := r.Roots[a.Name]
		if a.Verb != barrier.VerbCreate || a.Group != ownershipRoots.Group || a.Resource != ownershipRoots.Resource || !ok || root.UID != "" || a.UID == "" {
			continue
		}
		live, err := d.dyn.Resource(ownershipRoots).Namespace(d.ns).Get(ctx, a.Name, metav1.GetOptions{})
		if err == nil && live.GetUID() == a.UID {
			return false, d.rs.Ready(ctx, d.env, a.Name, a.UID)
		}
	}
	open, err := d.w.ResolvePending(ctx)
	if err != nil {
		return false, err
	}
	if len(open) > 0 {
		return false, fmt.Errorf("%d writes still pending, first %s: %s", len(open), open[0].ID, open[0].Missing)
	}
	_, prepared := r.Snapshots[rev]
	switch {
	case r.Candidate == rev:
		return false, d.prepare(ctx, rev, s, r)
	case r.Candidate == 0 && !prepared:
		var components []roots.Component
		for _, root := range s.Roots {
			components = append(components, roots.Component{Name: root.Name, Content: root.Content, GVR: ownershipRoots, RefersTo: root.RefersTo})
		}
		_, _, err := d.rs.Prepare(ctx, d.env, 1, rev, components)
		return false, err
	case r.Candidate == 0:
		return d.retire(ctx, r)
	default:
		return false, fmt.Errorf("revision %d is the candidate, not %d", r.Candidate, rev)
	}
}

// prepare takes the next step of the candidate: create a root, or apply an object of a root,
// or confirm the revision once everything is applied. A refusal the revision cannot get
// past (an object the API server finds invalid, a name that is not the root's) abandons it.
func (d *primitiveSequenceDriver) prepare(ctx context.Context, rev int64, s celldelivery.Snapshot, r roots.Record) error {
	snapshot := r.Snapshots[rev]
	for _, sr := range s.Roots {
		name := snapshot[sr.Name]
		root := r.Roots[name]
		if root.UID == "" {
			obj := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": loopruntimev1.GroupVersion.String(), "kind": "OwnershipRoot",
				"metadata": map[string]any{"namespace": d.ns, "name": name, "labels": map[string]any{
					celldelivery.TenantUIDLabel: d.identity.TenantUID, celldelivery.ProjectUIDLabel: d.identity.ProjectUID,
					celldelivery.EnvironmentUIDLabel: d.identity.EnvironmentUID,
				}},
				"spec": map[string]any{"releaseUID": string(d.release), "component": sr.Name, "unit": string(sr.Unit), "content": sr.Content, "revision": root.Revision},
			}}
			if _, err := d.w.Create(ctx, obj); err != nil {
				if apierrors.IsAlreadyExists(err) {
					return fmt.Errorf("%w: root %s stays without its UID: %w", errRootWithoutUID, name, err)
				}
				return err
			}
			return d.rs.Ready(ctx, d.env, name, obj.GetUID())
		}
		owner := &loopruntimev1.OwnershipRoot{ObjectMeta: metav1.ObjectMeta{Namespace: d.ns, Name: name, UID: root.UID}}
		for _, so := range s.Objects {
			if so.Root != sr.Name {
				continue
			}
			raw, err := json.Marshal(so.Manifest)
			if err != nil {
				return err
			}
			obj, err := celldelivery.Prepare(raw, celldelivery.Target{Namespace: d.ns, Identity: d.identity})
			if err != nil {
				return err
			}
			if err := celldelivery.OwnedBy(obj, owner); err != nil {
				return err
			}
			wrote, err := d.apply(ctx, obj, root.UID)
			if apierrors.IsInvalid(err) || errors.Is(err, errForeignObject) {
				if aerr := d.rs.Abandon(ctx, d.env, 1, rev); aerr != nil {
					// Only the abandonment's error goes on: the refusal it answers is expected,
					// and a later step retries the abandonment.
					return fmt.Errorf("abandon revision %d, which the cell refused (%v): %w", rev, err, aerr)
				}
				return nil
			}
			if err != nil || wrote {
				return err
			}
		}
	}
	return d.rs.Confirm(ctx, d.env, 1, rev)
}

// apply writes obj through the barrier, but only over an object of its own root: an object of
// the name that does not name rootUID as its controller is someone else's.
func (d *primitiveSequenceDriver) apply(ctx context.Context, obj *unstructured.Unstructured, rootUID types.UID) (bool, error) {
	gvk := obj.GroupVersionKind()
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvk)
	err := d.reader.Get(ctx, client.ObjectKeyFromObject(obj), live)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return false, err
	default:
		if ref := metav1.GetControllerOf(live); ref == nil || ref.UID != rootUID {
			return false, fmt.Errorf("%w: %s %s/%s (UID %s)", errForeignObject, gvk.Kind, obj.GetNamespace(), obj.GetName(), live.GetUID())
		}
	}
	id, err := d.w.Apply(ctx, obj, releaseapply.FieldManagerFinalizer)
	return id != "", err
}

// retire takes the next step of the retirement of the roots no revision uses: decide one, or
// move one decided towards Gone. It reports settled when none is left.
func (d *primitiveSequenceDriver) retire(ctx context.Context, r roots.Record) (bool, error) {
	protected := r.Protected()
	names := make([]string, 0, len(r.Roots))
	for name := range r.Roots {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		root := r.Roots[name]
		switch root.State {
		case roots.StatePreparing, roots.StateRetained:
			if protected[name] {
				continue
			}
			plan, err := d.rs.PlanRetire(ctx, d.env, 1, name)
			if err != nil {
				return false, err
			}
			return false, d.rs.CommitRetire(ctx, plan)
		case roots.StateRetiring, roots.StateTerminating:
			st, err := d.del.Delete(ctx, d.env, name)
			if err == nil && st == roots.StateTerminating {
				return false, fmt.Errorf("%w: %s", errWaiting, name)
			}
			return false, err
		}
	}
	return true, nil
}

// activeRoots are the UIDs of the roots of the confirmed revision and of every root the
// environment ever had.
func activeRoots(r roots.Record) (active, all map[types.UID]bool) {
	active, all = map[types.UID]bool{}, map[types.UID]bool{}
	for _, root := range r.Roots {
		if root.UID != "" {
			all[root.UID] = true
		}
	}
	for _, name := range r.Snapshots[r.Confirmed] {
		if uid := r.Roots[name].UID; uid != "" && r.Confirmed != 0 {
			active[uid] = true
		}
	}
	return active, all
}

// confirmedComponents are the components of the confirmed revision with their content.
func confirmedComponents(r roots.Record) map[string]string {
	out := map[string]string{}
	if r.Confirmed == 0 {
		return out
	}
	for c, name := range r.Snapshots[r.Confirmed] {
		out[c] = r.Roots[name].Content
	}
	return out
}
