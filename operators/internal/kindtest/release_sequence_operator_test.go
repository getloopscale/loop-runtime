// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// sequenceOperator is one process of the cell operator as the release sequence tests run it:
// the production releaseapply.Reconciler, with the production releaseapply.Applier as its
// Effects, takes every step up to the revision's objects applied or its stall, and confirms or
// gives up the revision on the outcome the release records (Settle). The outcome is the API's:
// the test records it as the delivery agent does, succeeded for a revision applied and failed
// for one that stalled. The roots no revision uses are retired by the same Applier, on the
// passes of the revision once it is confirmed or given up.
type sequenceOperator struct {
	env, ns string
	rec     *releaseapply.Reconciler
	applier *releaseapply.Applier
	reader  client.Client
	rs      *roots.Store
}

// newSequenceOperator is one operator process, all of whose requests go through cfg.
func newSequenceOperator(cfg *rest.Config, env, ns string) (*sequenceOperator, error) {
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
	applier := &releaseapply.Applier{Client: c, Dynamic: d, Reader: c, Writes: writes, Roots: rs, Generation: 1, Operator: operatorSubject()[0],
		Events: events.NewFakeRecorder(100), Dependents: &barrier.Verifier{Client: c, Discovery: disco, Dynamic: d}}
	rec, err := releaseapply.New(releaseapply.Reconciler{Client: c, Reader: c, Effects: applier, Events: applier.Events})
	if err != nil {
		return nil, err
	}
	return &sequenceOperator{env: env, ns: ns, rec: rec, applier: applier, reader: c, rs: rs}, nil
}

// errRequeued is a pass of the reconciler that asked to be run again: an attempt still open,
// or an object that moved since its read.
var errRequeued = errors.New("the reconciler asked to run again")

// stalled is the Stalled condition the effects set on the release's current generation.
func stalled(release *loopruntimev1.EnvironmentRelease) *metav1.Condition {
	c := meta.FindStatusCondition(release.Status.Conditions, loopruntimev1.TypeStalled)
	if c == nil || c.Status != metav1.ConditionTrue || c.ObservedGeneration != release.Generation {
		return nil
	}
	return c
}

// step takes one step towards revision rev and reports whether the environment settled on it:
// the revision confirmed or abandoned, every root it does not use gone, nothing pending at the
// barrier.
func (o *sequenceOperator) step(ctx context.Context, rev int64) (bool, error) {
	r, err := o.rs.Get(ctx, o.env)
	if err != nil {
		return false, err
	}
	if _, prepared := r.Snapshots[rev]; r.Candidate == 0 && prepared {
		return o.retire(ctx)
	}
	if r.Candidate != 0 && r.Candidate != rev {
		return false, fmt.Errorf("revision %d is the candidate, not %d", r.Candidate, rev)
	}
	release := &loopruntimev1.EnvironmentRelease{}
	if err := o.reader.Get(ctx, client.ObjectKey{Namespace: o.ns, Name: releaseName}, release); err != nil {
		return false, err
	}
	if release.Spec.Revision != rev {
		return false, fmt.Errorf("the release is at revision %d, not %d", release.Spec.Revision, rev)
	}
	if c := stalled(release); c != nil {
		if r.Candidate == rev {
			// The API fails the operation of a revision the cell reports stalled; the reconciler
			// gives it up on that outcome.
			return false, o.decide(ctx, release, loopruntimev1.CandidateFailed)
		}
		// Stalled before its roots were prepared (a snapshot the operator cannot read): nothing
		// of it is in the cell, and nothing will be.
		return true, nil
	}
	// Whether this pass runs the effects, decided on the read the reconciler makes next: once
	// the finalizer and the intent are on record, a pass that ends with no error and no
	// requeue has applied every object of the revision, or stalled it.
	effects := release.DeletionTimestamp == nil && slices.Contains(release.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) && releaseapply.Admit(release).Effects
	res, err := o.rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: o.ns, Name: releaseName}})
	switch {
	case err != nil:
		return false, err
	case res.Requeue || res.RequeueAfter > 0:
		return false, fmt.Errorf("%w (after %s)", errRequeued, res.RequeueAfter)
	case !effects:
		return false, nil
	}
	if err := o.reader.Get(ctx, client.ObjectKey{Namespace: o.ns, Name: releaseName}, release); err != nil {
		return false, err
	}
	if stalled(release) != nil {
		// The next step records its failure.
		return false, nil
	}
	return false, o.decide(ctx, release, loopruntimev1.CandidateSucceeded)
}

// decide records on the release the outcome the API gave the operation of its revision, as
// the delivery agent does, and runs the reconciler, which settles the candidate on it.
func (o *sequenceOperator) decide(ctx context.Context, release *loopruntimev1.EnvironmentRelease, outcome loopruntimev1.CandidateOutcomeValue) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": release.ResourceVersion},
		"status": map[string]any{"candidateOutcome": map[string]any{
			"epoch": release.Spec.Epoch, "revision": release.Spec.Revision, "outcome": string(outcome),
		}},
	})
	if err != nil {
		return err
	}
	if _, err := adminDyn.Resource(environmentReleases).Namespace(o.ns).Patch(ctx, releaseName, types.MergePatchType, patch, metav1.PatchOptions{}, "status"); err != nil {
		return fmt.Errorf("record the outcome %s of revision %d: %w", outcome, release.Spec.Revision, err)
	}
	res, err := o.rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: o.ns, Name: releaseName}})
	if err != nil {
		return err
	}
	r, err := o.rs.Get(ctx, o.env)
	if err != nil {
		return err
	}
	if r.Candidate == release.Spec.Revision {
		return fmt.Errorf("%w: revision %d is still the candidate after its outcome %s (after %s)", errRequeued, release.Spec.Revision, outcome, res.RequeueAfter)
	}
	return nil
}

// retire runs a pass of the reconciler once the revision is confirmed or given up, which
// retires the roots no revision uses (releaseapply.Applier), and reports settled once none is
// left and a pass changed nothing on the release: a pass that settles an outcome or writes a
// status ends before the retirement, and the environment settles only on one that ran it to
// its end, so what the retirement does past its last root is in the trace too.
func (o *sequenceOperator) retire(ctx context.Context) (bool, error) {
	before := &loopruntimev1.EnvironmentRelease{}
	if err := o.reader.Get(ctx, client.ObjectKey{Namespace: o.ns, Name: releaseName}, before); err != nil {
		return false, err
	}
	res, err := o.rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: o.ns, Name: releaseName}})
	if err != nil {
		return false, err
	}
	r, err := o.rs.Get(ctx, o.env)
	if err != nil {
		return false, err
	}
	after := &loopruntimev1.EnvironmentRelease{}
	if err := o.reader.Get(ctx, client.ObjectKey{Namespace: o.ns, Name: releaseName}, after); err != nil {
		return false, err
	}
	if retired(r) && after.ResourceVersion == before.ResourceVersion {
		return true, nil
	}
	return false, fmt.Errorf("%w (after %s): roots left, or the pass wrote the release", errRequeued, res.RequeueAfter)
}

// retired is whether the record holds no root that no revision uses and none being retired.
func retired(r roots.Record) bool {
	protected := r.Protected()
	for name, root := range r.Roots {
		switch root.State {
		case roots.StatePreparing, roots.StateRetained:
			if !protected[name] {
				return false
			}
		case roots.StateRetiring, roots.StateTerminating:
			return false
		}
	}
	return true
}
