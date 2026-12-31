// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package cellretirement retires, as the cell operator, the environments core deleted: an
// environment whose registration carries a tombstone that covers its epoch (the tombstone
// contract, A11 to A15). The tombstone is the only trigger: core writes it, and the delivery
// agent writes nothing for a deletion.
//
// A step finds the environment's namespaces by label (the delivery label and the environment's
// UID, which only the registry writer can set together), opens the environment's barrier record
// with them when it has none, holds each one, records the deletion's key in the record, and
// then runs the deletion on the write barrier (package envdeletion), which closes the record,
// drains it, deletes the namespaces, releases the releases and ends on a proof of absence. The
// record Deleted at the deletion's key is what the delivery agent confirms the retire on.
// A namespace the label list finds that the record does not name, or the reverse, stops the
// step with nothing deleted.
package cellretirement

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/operators/internal/envdeletion"
)

// ReasonNoTombstone: the registration carries no tombstone that covers its epoch with the
// deletion's revision. Nothing is read or written for the environment.
const ReasonNoTombstone envdeletion.Reason = "NoTombstone"

// Retirer runs one environment's retirement as the operator, under the leader generation of
// the release operator it runs in: a retirement under another generation would fence the
// release operator's writes, or be fenced by them.
type Retirer struct {
	// Client reads from the API server, never from a cache, and writes as the operator through
	// the barrier (barrier.SendAuditIDs).
	Client     client.Client
	Dynamic    dynamic.Interface
	Writes     *barrier.Store
	Verifier   *barrier.Verifier
	Audit      barrier.AuditLog
	Generation int64
	// Operator is the subject each hold binds the inventory to: the operator's ServiceAccount.
	Operator rbacv1.Subject
}

func pending(reason envdeletion.Reason, format string, args ...any) envdeletion.Outcome {
	return envdeletion.Outcome{Phase: envdeletion.PhasePending, Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// covers reports whether the registration's tombstone is a deletion the cell may act on: its
// epoch covers the registration's, and it carries the deletion's revision, the key the agent
// confirms against.
func covers(reg *loopruntimev1.EnvironmentRegistration) bool {
	t := reg.Spec.Tombstone
	return t != nil && t.DeletedUpToEpoch >= reg.Spec.Epoch && t.DeletedAtRevision >= 1
}

// Step takes the retirement of the registration's environment as far as it can on what it
// reads now. Call it again until it returns PhaseDeleted.
func (r *Retirer) Step(ctx context.Context, reg *loopruntimev1.EnvironmentRegistration) (envdeletion.Outcome, error) {
	if !covers(reg) {
		return pending(ReasonNoTombstone, "the registration %s has no tombstone covering its epoch %d with the deletion's revision", reg.Name, reg.Spec.Epoch), nil
	}
	env := reg.Spec.Identity.EnvironmentUID
	live, err := r.labelled(ctx, env)
	if err != nil {
		return envdeletion.Outcome{}, err
	}
	names := make([]string, 0, len(live))
	for _, n := range live {
		names = append(names, n.Name)
	}
	rec, err := r.Writes.Get(ctx, env)
	if apierrors.IsNotFound(err) {
		// A4: an environment the release operator never wrote for has no record. The retirement
		// opens it with the namespaces the label list finds, and holds them, before it closes it.
		if err := r.Writes.Open(ctx, env, r.Generation, names...); err != nil {
			return envdeletion.Outcome{}, err
		}
		rec, err = r.Writes.Get(ctx, env)
	}
	if err != nil {
		return envdeletion.Outcome{}, err
	}
	if rec.Phase == barrier.PhaseDeleted {
		// A tombstone raised after the proof is recorded too, so the agent confirms the newer
		// retire, but only while no namespace carries the environment's labels again.
		if len(live) > 0 {
			// A namespace released on record that still terminates waits for its parameter:
			// the proof found nothing else, and the retirement releases it now (#2030).
			if err := r.releaseParameters(ctx, rec, live); err != nil {
				return envdeletion.Outcome{}, err
			}
			return pending(envdeletion.ReasonNamespaceNotExclusive, "the record of %s is Deleted and the label list finds %v", env, names), nil
		}
		if err := r.recordKey(ctx, env, reg); err != nil {
			return envdeletion.Outcome{}, err
		}
		return envdeletion.Outcome{Phase: envdeletion.PhaseDeleted}, nil
	}
	// Before the close the label list and the record name the same namespaces. After it, a
	// namespace of the record may be gone, deleted by the retirement; one the label list finds
	// that the record does not name is never the retirement's to delete.
	recorded := slices.Sorted(slices.Values(rec.Namespaces))
	extra := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(recorded, n) })
	if len(extra) > 0 || (rec.Phase == barrier.PhaseOpen && !slices.Equal(names, recorded)) {
		return pending(envdeletion.ReasonNamespaceNotExclusive, "the label list of %s finds the namespaces %v and the record names %v", env, names, recorded), nil
	}
	if rec.Phase == barrier.PhaseOpen {
		if err := r.hold(ctx, env, rec, live); err != nil {
			if errors.Is(err, barrier.ErrNotHeld) || apierrors.IsForbidden(err) {
				return pending(envdeletion.ReasonNamespaceNotExclusive, "%v", err), nil
			}
			return envdeletion.Outcome{}, err
		}
	}
	if err := r.recordKey(ctx, env, reg); err != nil {
		return envdeletion.Outcome{}, err
	}
	authorized, reason, err := r.authorize(ctx, reg, recorded, live)
	if err != nil {
		return envdeletion.Outcome{}, err
	}
	if reason != "" {
		return pending(envdeletion.ReasonNamespaceNotExclusive, "%s", reason), nil
	}
	d := &envdeletion.Deleter{Client: r.Client, Dynamic: r.Dynamic, Writes: r.Writes, Verifier: r.Verifier, Audit: r.Audit}
	return d.Step(ctx, env, authorized)
}

// releaseParameters removes CellEnvironmentFinalizer from the CellEnvironment of each namespace
// of a Deleted record that terminates under the UID the record released, once the namespace
// controller is deleting the parameter, each conditional on the version read. A parameter that
// is not being deleted keeps it: the namespace controller has not reached it, or nobody is
// deleting the namespace. The barrier admits the removal only on such a record
// (WebhookConfig.parameterReleased).
func (r *Retirer) releaseParameters(ctx context.Context, rec barrier.Record, live []corev1.Namespace) error {
	for _, n := range live {
		released, ok := rec.ReleasedUID(n.Name)
		if !ok || released != n.UID || n.DeletionTimestamp == nil {
			continue
		}
		p := &loopruntimev1.CellEnvironment{}
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: n.Name, Name: loopruntimev1.CellEnvironmentParameterName}, p)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return fmt.Errorf("read the parameter of %s: %w", n.Name, err)
		}
		if p.DeletionTimestamp == nil || !slices.Contains(p.Finalizers, loopruntimev1.CellEnvironmentFinalizer) {
			continue
		}
		p.Finalizers = slices.DeleteFunc(p.Finalizers, func(f string) bool { return f == loopruntimev1.CellEnvironmentFinalizer })
		if err := r.Client.Update(ctx, p); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("release the parameter of %s: %w", n.Name, err)
		}
	}
	return nil
}

// labelled lists the namespaces of the environment, by name.
func (r *Retirer) labelled(ctx context.Context, env string) ([]corev1.Namespace, error) {
	var list corev1.NamespaceList
	if err := r.Client.List(ctx, &list, client.MatchingLabels{deliveryagent.DeliveryNamespaceLabel: "true", barrier.EnvironmentLabel: env}); err != nil {
		return nil, fmt.Errorf("list the namespaces of %s: %w", env, err)
	}
	slices.SortFunc(list.Items, func(a, b corev1.Namespace) int {
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		}
		return 0
	})
	return list.Items, nil
}

// hold takes the operator's hold of each namespace of an open record, under the retirement's
// generation, before the record closes (A15): the proof of absence lists a namespace only
// through its hold. A namespace already terminating is not held, and the deletion then says it
// is not exclusive.
func (r *Retirer) hold(ctx context.Context, env string, rec barrier.Record, live []corev1.Namespace) error {
	switch {
	case rec.Generation > r.Generation:
		return fmt.Errorf("%w: leader generation %d, and the record of %s is at %d: a later leader took over",
			barrier.ErrStaleGeneration, r.Generation, env, rec.Generation)
	case rec.Generation < r.Generation:
		if err := r.Writes.Advance(ctx, env, r.Generation); err != nil {
			return err
		}
	}
	w := &barrier.Writer{Client: r.Client, Dynamic: r.Dynamic, Record: r.Writes, Environment: env, Generation: r.Generation, Audit: r.Audit}
	for _, n := range live {
		if n.DeletionTimestamp != nil {
			continue
		}
		if err := w.Hold(ctx, n.Name, r.Operator); err != nil {
			return err
		}
	}
	return nil
}

// recordKey writes the deletion's key in the record, conditional on the version read, before
// the first DELETE (A3): the agent confirms the retire only on a record Deleted at a key not
// older than its command's.
func (r *Retirer) recordKey(ctx context.Context, env string, reg *loopruntimev1.EnvironmentRegistration) error {
	want := map[string]string{
		deliveryagent.RetireEpochKey:             strconv.FormatInt(reg.Spec.Tombstone.DeletedUpToEpoch, 10),
		deliveryagent.RetireRevisionKey:          strconv.FormatInt(reg.Spec.Tombstone.DeletedAtRevision, 10),
		deliveryagent.RetireRestoreGenerationKey: strconv.FormatInt(loopruntimev1.RestoreGenerationOf(reg.Spec.RestoreGeneration), 10),
	}
	return r.Writes.ChangeExtra(ctx, env, func(_ barrier.Record, extra map[string]string) (bool, error) {
		changed := false
		for k, v := range want {
			if extra[k] != v {
				extra[k] = v
				changed = true
			}
		}
		return changed, nil
	})
}

// authorize pins each namespace of the record to the UID it has now and the role the
// registration, or else the namespace's parameter, gives it. A namespace of the record that is
// gone keeps the registration's UID and role, or none and App: the deletion only proves it
// absent, and the role only orders DELETEs. A live namespace with no role is not the
// retirement's to order.
func (r *Retirer) authorize(ctx context.Context, reg *loopruntimev1.EnvironmentRegistration, recorded []string, live []corev1.Namespace) ([]loopruntimev1.AuthorizedNamespace, string, error) {
	out := make([]loopruntimev1.AuthorizedNamespace, 0, len(recorded))
	for _, name := range recorded {
		var registered *loopruntimev1.AuthorizedNamespace
		for i := range reg.Spec.Namespaces {
			if reg.Spec.Namespaces[i].Name == name {
				registered = &reg.Spec.Namespaces[i]
			}
		}
		i := slices.IndexFunc(live, func(n corev1.Namespace) bool { return n.Name == name })
		if i < 0 {
			gone := loopruntimev1.AuthorizedNamespace{Name: name, Role: loopruntimev1.NamespaceRoleApp}
			if registered != nil {
				gone = *registered
			}
			out = append(out, gone)
			continue
		}
		n := live[i]
		if registered != nil {
			if registered.UID != string(n.UID) {
				return nil, fmt.Sprintf("namespace %s has UID %s; the registration authorizes UID %s", n.Name, n.UID, registered.UID), nil
			}
			out = append(out, *registered)
			continue
		}
		p := &loopruntimev1.CellEnvironment{}
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: n.Name, Name: loopruntimev1.CellEnvironmentParameterName}, p)
		switch {
		case apierrors.IsNotFound(err):
			return nil, fmt.Sprintf("namespace %s has no role in the registration nor a parameter", n.Name), nil
		case err != nil:
			return nil, "", fmt.Errorf("read the parameter of %s: %w", n.Name, err)
		}
		if p.Spec.NamespaceUID != string(n.UID) {
			return nil, fmt.Sprintf("namespace %s has UID %s; its parameter names UID %s", n.Name, n.UID, p.Spec.NamespaceUID), nil
		}
		out = append(out, loopruntimev1.AuthorizedNamespace{Name: n.Name, UID: string(n.UID), Role: p.Spec.Role})
	}
	return out, "", nil
}
