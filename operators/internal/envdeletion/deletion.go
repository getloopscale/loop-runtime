// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package envdeletion ends an environment in a cell on the write barrier (B9 in the operator
// deploy design, section 6.4).
//
// The deletion closes the environment's record, so the barrier admits no new write for it,
// and waits until every write admitted before the close has evidence of its end. Until then
// it deletes nothing: a CREATE admitted and not stored yet may be stored after a namespace is
// gone, and no timeout tells it from one that never will be. With the record drained, it
// checks that each namespace is the one the registration authorized and the record names,
// labeled for the environment and held by the operator, and that a complete listing of it
// succeeds; then it deletes the application namespace and after it the execution namespace,
// each conditional on the UID and resourceVersion it read. The namespace controller collects
// what they hold. The releases go with that collection: the operator never deletes one, and
// removes its finalizer only from a release the namespace controller is deleting, in a
// terminating namespace of a drained environment. The environment ends with the proof of
// absence of package barrier (Verifier.Finish), which is the only way to Deleted.
//
// A step never removes a finalizer it does not own, never deletes a namespace of another
// identity and never treats a timeout as evidence. A step that cannot go on says why.
package envdeletion

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// Phase is where the deletion of an environment stands after a step.
type Phase string

const (
	// PhasePending: the deletion goes on at a later step; Reason says what it waits for.
	PhasePending Phase = "DeletionPending"
	// PhaseDeleted: the environment's record is Deleted, on a proof of absence.
	PhaseDeleted Phase = "Deleted"
)

// Reason says why a deletion is still pending. The values are a contract with whoever
// reports the deletion (the delivery agent's status, the API).
type Reason string

const (
	// ReasonEvidenceUnavailable: a write admitted before the close has no evidence of its
	// end yet (Outcome.Open). Nothing is deleted until it has.
	ReasonEvidenceUnavailable Reason = "EvidenceUnavailable"
	// ReasonNamespaceNotExclusive: a namespace is not the one authorized and on record, is
	// not labeled for the environment, has no hold of the operator, or cannot be listed in
	// full. Nothing is deleted.
	ReasonNamespaceNotExclusive Reason = "NamespaceNotExclusive"
	// ReasonAbsenceNotProven: the namespaces are deleted and the proof that they are empty
	// does not hold yet.
	ReasonAbsenceNotProven Reason = "AbsenceNotProven"
)

// Outcome is what one step left.
type Outcome struct {
	Phase   Phase
	Reason  Reason
	Message string
	// Open are the attempts the deletion waits for, with what their evidence lacks.
	Open []barrier.OpenAttempt
}

// Deleter runs the deletion of the environments of a cell as the operator.
type Deleter struct {
	// Client reads from the API server, never from a cache, and writes as the operator.
	Client client.Client
	// Dynamic reads the objects of pending attempts at the resource they were sent to.
	Dynamic  dynamic.Interface
	Writes   *barrier.Store
	Verifier *barrier.Verifier
	// Audit is the cluster's audit log, when the operator can read one: a source of evidence
	// for an attempt no read can end.
	Audit barrier.AuditLog
}

func pending(reason Reason, format string, args ...any) Outcome {
	return Outcome{Phase: PhasePending, Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// Step takes the deletion of environment as far as it can on what it reads now. namespaces
// are the namespaces the environment's registration authorizes. Call it again until it
// returns PhaseDeleted; an error is a failure the next step may not repeat.
func (d *Deleter) Step(ctx context.Context, environment string, namespaces []loopruntimev1.AuthorizedNamespace) (Outcome, error) {
	r, err := d.Writes.Get(ctx, environment)
	if err != nil {
		return Outcome{}, err
	}
	if r.Phase == barrier.PhaseDeleted {
		return Outcome{Phase: PhaseDeleted}, nil
	}
	if err := d.Writes.Close(ctx, environment); err != nil {
		return Outcome{}, err
	}
	if r, err = d.Writes.Get(ctx, environment); err != nil {
		return Outcome{}, err
	}
	w := &barrier.Writer{Client: d.Client, Dynamic: d.Dynamic, Record: d.Writes, Environment: environment, Generation: r.Generation, Audit: d.Audit}
	open, err := w.ResolvePending(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if len(open) > 0 {
		ids := make([]string, 0, len(open))
		for _, a := range open {
			ids = append(ids, fmt.Sprintf("%s (%s %s/%s: %s)", a.ID, a.Verb, a.Namespace, a.Name, a.Missing))
		}
		out := pending(ReasonEvidenceUnavailable, "%d write(s) admitted before the close have no evidence of their end: %s", len(open), strings.Join(ids, "; "))
		out.Open = open
		return out, nil
	}
	if r, err = d.Writes.Get(ctx, environment); err != nil {
		return Outcome{}, err
	}
	if !r.Drained() {
		return pending(ReasonEvidenceUnavailable, "the record of %s holds %d pending write(s): %s", environment, len(r.Pending), strings.Join(r.PendingIDs(), ", ")), nil
	}
	ordered, reason, err := d.authorized(r, namespaces)
	if err != nil {
		return Outcome{}, err
	}
	if reason != "" {
		return pending(ReasonNamespaceNotExclusive, "%s", reason), nil
	}
	// Every namespace is checked before the first DELETE: one that does not hold stops both.
	live := make([]*corev1.Namespace, len(ordered))
	for i, ns := range ordered {
		n, reason, err := d.exclusive(ctx, environment, r, ns)
		if err != nil {
			return Outcome{}, err
		}
		if reason != "" {
			return pending(ReasonNamespaceNotExclusive, "%s", reason), nil
		}
		live[i] = n
	}
	for _, n := range live {
		if n == nil {
			continue
		}
		uid, rv := n.UID, n.ResourceVersion
		// The cleanup admission admits the DELETE only for this name and UID on record, and the
		// barrier the removal of the finalizer of a release in it (#1528). A namespace someone
		// else is already deleting goes on record too, or its releases would keep it for ever.
		if err := d.Writes.MarkDeleting(ctx, environment, n.Name, uid); err != nil {
			if errors.Is(err, barrier.ErrNamespaceReplaced) {
				return pending(ReasonNamespaceNotExclusive, "%v", err), nil
			}
			return Outcome{}, fmt.Errorf("put the deletion of namespace %s of %s on record: %w", n.Name, environment, err)
		}
		if n.DeletionTimestamp != nil {
			continue
		}
		if err := d.Client.Delete(ctx, n, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil && !apierrors.IsNotFound(err) {
			if apierrors.IsConflict(err) {
				return pending(ReasonNamespaceNotExclusive, "namespace %s changed since it was checked: %v", n.Name, err), nil
			}
			return Outcome{}, fmt.Errorf("delete namespace %s of %s: %w", n.Name, environment, err)
		}
	}
	for _, ns := range ordered {
		if err := d.releaseReleases(ctx, environment, ns); err != nil {
			return Outcome{}, err
		}
	}
	if err := d.Verifier.Finish(ctx, d.Writes, environment); err != nil {
		if errors.Is(err, barrier.ErrNotAbsent) || errors.Is(err, barrier.ErrNotDrained) ||
			errors.Is(err, barrier.ErrIncompleteListing) || errors.Is(err, barrier.ErrStaleProof) {
			return pending(ReasonAbsenceNotProven, "%v", err), nil
		}
		return Outcome{}, err
	}
	return Outcome{Phase: PhaseDeleted}, nil
}

// authorized orders the registration's namespaces, application first, and checks that they
// are exactly the record's. It returns a reason when they are not.
func (d *Deleter) authorized(r barrier.Record, namespaces []loopruntimev1.AuthorizedNamespace) ([]loopruntimev1.AuthorizedNamespace, string, error) {
	rank := map[loopruntimev1.NamespaceRole]int{loopruntimev1.NamespaceRoleApp: 0, loopruntimev1.NamespaceRoleRun: 1}
	ordered := slices.Clone(namespaces)
	names := make([]string, 0, len(ordered))
	for _, ns := range ordered {
		if _, ok := rank[ns.Role]; !ok {
			return nil, fmt.Sprintf("namespace %s has the role %q, which this operator does not know", ns.Name, ns.Role), nil
		}
		names = append(names, ns.Name)
	}
	sort.SliceStable(ordered, func(i, j int) bool { return rank[ordered[i].Role] < rank[ordered[j].Role] })
	recorded := slices.Clone(r.Namespaces)
	slices.Sort(names)
	slices.Sort(recorded)
	if !slices.Equal(names, recorded) {
		return nil, fmt.Sprintf("the registration authorizes the namespaces %v and the record names %v", names, recorded), nil
	}
	return ordered, "", nil
}

// exclusive reads one namespace of the environment and says whether it may be deleted. It
// returns nil for a namespace already gone, or created again for cleanup, which the proof of
// absence takes over.
func (d *Deleter) exclusive(ctx context.Context, environment string, r barrier.Record, ns loopruntimev1.AuthorizedNamespace) (*corev1.Namespace, string, error) {
	n := &corev1.Namespace{}
	err := d.Client.Get(ctx, client.ObjectKey{Name: ns.Name}, n)
	switch {
	case apierrors.IsNotFound(err):
		return nil, "", nil
	case err != nil:
		return nil, "", fmt.Errorf("read namespace %s of %s: %w", ns.Name, environment, err)
	}
	if n.Labels[barrier.CleanupLabel] == environment {
		return nil, "", nil
	}
	if n.UID != types.UID(ns.UID) {
		return nil, fmt.Sprintf("namespace %s has UID %s; the registration authorizes UID %s", ns.Name, n.UID, ns.UID), nil
	}
	if v, ok := n.Labels[barrier.EnvironmentLabel]; !ok || v != environment {
		return nil, fmt.Sprintf("namespace %s is not labeled %s=%s", ns.Name, barrier.EnvironmentLabel, environment), nil
	}
	if n.DeletionTimestamp != nil {
		return n, "", nil
	}
	if _, err := d.Verifier.Inventory(ctx, ns.Name, r.GVRs()); err != nil {
		if errors.Is(err, barrier.ErrNotHeld) || errors.Is(err, barrier.ErrIncompleteListing) {
			return nil, fmt.Sprintf("namespace %s: %v", ns.Name, err), nil
		}
		return nil, "", err
	}
	return n, "", nil
}

// releaseReleases removes the operator's finalizer from the releases of the environment that
// the namespace controller is deleting in a terminating namespace, each conditional on the
// version read. A release that is not being deleted keeps it: the operator never deletes a
// release, and a release of another environment is left alone.
func (d *Deleter) releaseReleases(ctx context.Context, environment string, ns loopruntimev1.AuthorizedNamespace) error {
	n := &corev1.Namespace{}
	if err := d.Client.Get(ctx, client.ObjectKey{Name: ns.Name}, n); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read namespace %s of %s: %w", ns.Name, environment, err)
	}
	if n.UID != types.UID(ns.UID) || n.DeletionTimestamp == nil {
		return nil
	}
	list := &loopruntimev1.EnvironmentReleaseList{}
	if err := d.Client.List(ctx, list, client.InNamespace(ns.Name)); err != nil {
		return fmt.Errorf("list the releases of namespace %s: %w", ns.Name, err)
	}
	for i := range list.Items {
		rel := &list.Items[i]
		if rel.DeletionTimestamp == nil || rel.Spec.Identity.EnvironmentUID != environment ||
			!slices.Contains(rel.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) {
			continue
		}
		rel.Finalizers = slices.DeleteFunc(rel.Finalizers, func(f string) bool { return f == loopruntimev1.EnvironmentReleaseFinalizer })
		// An update carries the resourceVersion read: a release that moved since is not
		// released on a stale read, and the next step reads it again.
		if err := d.Client.Update(ctx, rel); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("release the finalizer of %s/%s: %w", rel.Namespace, rel.Name, err)
		}
	}
	return nil
}
