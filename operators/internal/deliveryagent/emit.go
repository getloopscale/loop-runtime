// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Emit reports the newest status of every environment of the cell, whether or not it
// changed since the last one (StatusBinding Emit, under its fairness hypothesis H3: the
// agent keeps sending its newest status, so a status that was lost, or that the API
// refused while an acknowledgement or a rebind was still to come, is followed by another
// one the API can accept). Each status carries a sequence of its own, reserved in the
// environment's EnvironmentStatusRecord, so a status sent again is never one the API
// already accepted. An environment whose status could not be sent is logged and left to
// the next emission; only a gateway that stops serving the cell ends the emission, with
// ErrNotServed.
func (a *Agent) Emit(ctx context.Context) error {
	var regs loopruntimev1.EnvironmentRegistrationList
	if err := a.cfg.Reader.List(ctx, &regs, client.InNamespace(a.cfg.PlatformNamespace)); err != nil {
		return fmt.Errorf("list the cell's registrations: %w", err)
	}
	byEnvironment := map[string][]loopruntimev1.EnvironmentRegistration{}
	var order []string
	for _, r := range regs.Items {
		if r.Spec.CellID != a.cfg.CellID {
			continue
		}
		uid := r.Spec.Identity.EnvironmentUID
		if _, seen := byEnvironment[uid]; !seen {
			order = append(order, uid)
		}
		byEnvironment[uid] = append(byEnvironment[uid], r)
	}
	for _, uid := range order {
		t, why := targetOf(byEnvironment[uid], uid, a.cfg.CellID)
		if why != "" {
			a.cfg.Log.V(1).Info("no status for the environment", "environment", uid, "reason", why)
			continue
		}
		if err := a.emit(ctx, uid, t); err != nil {
			if errors.Is(err, ErrNotServed) {
				return err
			}
			a.cfg.Log.Error(err, "no status for the environment this time", "environment", uid)
		}
	}
	return nil
}

// targetOf is the App namespace and identity of an environment from its registrations in
// the cell, or why there is none to report: as for a command, exactly one registration
// with exactly one App namespace.
func targetOf(regs []loopruntimev1.EnvironmentRegistration, environmentUID, cellID string) (target, string) {
	if len(regs) != 1 {
		return target{}, fmt.Sprintf("environment %s has %d registrations in cell %s", environmentUID, len(regs), cellID)
	}
	app := appNamespaces(regs[0])
	if len(app) != 1 {
		return target{}, fmt.Sprintf("the registration of environment %s has %d App namespaces", environmentUID, len(app))
	}
	return target{namespace: app[0], identity: regs[0].Spec.Identity}, ""
}

// emit is one emission (StatusEmission.tla): observe the release, reserve the next
// sequence in the record by an update conditional on the record read, read the release
// again, and send only if the release is still the one observed (same UID and
// resourceVersion, which never comes back). Otherwise the reservation is a gap: the
// status is not sent, and the next emission observes again.
func (a *Agent) emit(ctx context.Context, environmentUID string, t target) error {
	observed, err := a.read(ctx, t.namespace)
	switch {
	case err != nil:
		return fmt.Errorf("observe the release: %w", err)
	case observed == nil:
		return nil
	case observed.Spec.Identity != t.identity:
		return fmt.Errorf("the release in namespace %s is environment %s's, not %s's",
			t.namespace, observed.Spec.Identity.EnvironmentUID, t.identity.EnvironmentUID)
	}
	rec, err := a.records.Read(ctx, environmentUID)
	if err != nil {
		return err
	}
	// No record: its creation reserves sequence 1, and is refused if a record exists.
	res, err := a.records.Reserve(ctx, environmentUID, rec)
	if errors.Is(err, ErrRecordContended) {
		a.cfg.Log.V(1).Info("the status record changed while it was reserved on; the next emission reads it again", "environment", environmentUID)
		return nil
	}
	if err != nil {
		return err
	}
	again, err := a.read(ctx, t.namespace)
	switch {
	case err != nil:
		return fmt.Errorf("read the release again after reserving sequence %d: %w", res.Seq, err)
	case again == nil || again.UID != observed.UID || again.ResourceVersion != observed.ResourceVersion:
		a.cfg.Log.V(1).Info("the release changed while the sequence was reserved; the sequence is a gap",
			"environment", environmentUID, "seq", res.Seq)
		return nil
	}
	return a.send(ctx, statusOf(environmentUID, observed, res))
}

// statusOf is what the release observed reports under the reservation. Ready and
// ObservedGeneration are the operator's Ready condition as it stands; the API compares
// them with the generation and the key it expects.
func statusOf(environmentUID string, r *loopruntimev1.EnvironmentRelease, res Reservation) cellapi.Status {
	st := cellapi.Status{
		EnvironmentUID: environmentUID, ResourceUID: string(r.UID), RecordUID: string(res.RecordUID), Seq: res.Seq,
		PlacementEpoch: r.Spec.Epoch, Revision: r.Spec.Revision, Generation: r.Generation,
		SnapshotDigest: digestOf(r.Spec.Snapshot),
	}
	if c := meta.FindStatusCondition(r.Status.Conditions, loopruntimev1.TypeReady); c != nil {
		st.Ready = c.Status == metav1.ConditionTrue
		st.ObservedGeneration = c.ObservedGeneration
	}
	return st
}

// send reports one status once. A status whose outcome is unknown is not sent again
// as is: the next emission reports the newest status under a new sequence, which the API
// accepts whether or not this one arrived.
func (a *Agent) send(ctx context.Context, st cellapi.Status) error {
	log := a.cfg.Log.WithValues("environment", st.EnvironmentUID, "seq", st.Seq, "epoch", st.PlacementEpoch, "revision", st.Revision)
	err := a.cfg.Gateway.ReportStatus(ctx, st)
	switch code := cellapi.CodeOf(err); {
	case err == nil:
		log.V(1).Info("status accepted")
		return nil
	case code == cellapi.CodeUnauthenticated || code == cellapi.CodeForbidden:
		return notServed(err)
	case code == cellapi.CodeStatusAheadOfAck, code == cellapi.CodePairNotBound, code == cellapi.CodeStatusStale:
		// The binding or the acknowledgement comes through the outbox; a later status is
		// judged again.
		log.V(1).Info("status not accepted", "code", code)
		return nil
	case code != "":
		return fmt.Errorf("the gateway refused status %d: %w", st.Seq, err)
	}
	return fmt.Errorf("status %d has no answer: %w", st.Seq, err)
}
