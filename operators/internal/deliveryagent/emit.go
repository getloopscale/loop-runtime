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

// Reporter is the agent's status emitter, run beside the claim loop and elected with it:
// neither waits for the other, so a claim route that keeps failing does not stop the
// statuses, and a slow report does not delay a claim. It reports every environment, then
// waits StatusInterval, so two reports never overlap. A report the gateway refuses for
// the cell, or one that cannot list the registrations, backs off from StatusInterval up
// to MaxBackoff (or StatusInterval, when that is longer).
//
// The interval's default is the claim loop's PollInterval (cmd/cell-operator). The model
// asks only that reports go on (H3), not how often. A status the API refuses as ahead or
// not bound becomes acceptable after an acknowledgement or a rebind, which the agent
// handles in a claim round; reporting at the pace the agent claims an idle outbox is
// therefore the pace at which a refused status can turn into an accepted one.
type Reporter struct{ a *Agent }

// Reporter returns the agent's status emitter.
func (a *Agent) Reporter() *Reporter { return &Reporter{a: a} }

// NeedLeaderElection is true: the reporter runs where the agent claims.
func (r *Reporter) NeedLeaderElection() bool { return true }

// Start reports until ctx ends.
func (r *Reporter) Start(ctx context.Context) error {
	cfg := r.a.cfg
	ceiling := max(cfg.MaxBackoff, cfg.StatusInterval)
	backoff := cfg.StatusInterval
	for {
		err := r.a.Emit(ctx)
		wait := cfg.StatusInterval
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			cfg.Log.Error(err, "status report failed", "retry_in", backoff)
			wait, backoff = backoff, min(2*backoff, ceiling)
		default:
			backoff = cfg.StatusInterval
		}
		if err := cfg.Sleep(ctx, wait); err != nil {
			return nil
		}
	}
}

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
func targetOf(regs []loopruntimev1.EnvironmentRegistration, environmentUID, cellID string) (reported, string) {
	if len(regs) != 1 {
		return reported{}, fmt.Sprintf("environment %s has %d registrations in cell %s", environmentUID, len(regs), cellID)
	}
	app := appNamespaces(regs[0])
	if len(app) != 1 {
		return reported{}, fmt.Sprintf("the registration of environment %s has %d App namespaces", environmentUID, len(app))
	}
	return reported{target: target{namespace: app[0], identity: regs[0].Spec.Identity}, reg: regs[0].Spec}, ""
}

// reported is an environment the emitter reports: where its release is, and the
// registration that authorizes it.
type reported struct {
	target
	reg loopruntimev1.EnvironmentRegistrationSpec
}

// unauthorized is why the cell does not authorize the release r, or "": a release under
// the registration's tombstone, or of another epoch than the registration's. The agent
// fails or gives back any command for such a key (Agent.target), so a status of it would
// only make the API issue a rebind the agent refuses, again at every report.
func (t reported) unauthorized(r *loopruntimev1.EnvironmentRelease) string {
	switch {
	case t.reg.Tombstone != nil && t.reg.Tombstone.DeletedUpToEpoch >= r.Spec.Epoch:
		return fmt.Sprintf("the release is for epoch %d and the environment is deleted in the cell up to epoch %d", r.Spec.Epoch, t.reg.Tombstone.DeletedUpToEpoch)
	case r.Spec.Epoch != t.reg.Epoch:
		return fmt.Sprintf("the release is for epoch %d and the cell authorizes epoch %d", r.Spec.Epoch, t.reg.Epoch)
	}
	return ""
}

// emit is one emission (StatusEmission.tla): observe the release, reserve the next
// sequence in the record by an update conditional on the record read, read the release
// again, and send only if the release is still the one observed (same UID and
// resourceVersion, which never comes back). Otherwise the reservation is a gap: the
// status is not sent, and the next emission observes again.
func (a *Agent) emit(ctx context.Context, environmentUID string, t reported) error {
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
	if why := t.unauthorized(observed); why != "" {
		a.cfg.Log.V(1).Info("no status for the environment", "environment", environmentUID, "reason", why)
		return nil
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
// ObservedGeneration are the operator's Ready condition as it stands, which may be about
// an older generation than Generation: the API stores both, and whatever decides on
// readiness must compare ObservedGeneration with Generation (DeliveryProtocol.tla,
// CheckObservedGen).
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
