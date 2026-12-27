// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// Reasons of the Stalled condition the effects record. A stalled revision has no further
// effect until the spec changes.
const (
	// ReasonSnapshotInvalid: the snapshot of the spec is not one this operator reads.
	ReasonSnapshotInvalid = "SnapshotInvalid"
	// ReasonObjectInvalid: an object of the snapshot cannot be prepared for the namespace.
	ReasonObjectInvalid = "ObjectInvalid"
	// ReasonObjectNotOwned: an object of the snapshot exists, and no root of the environment
	// controls it.
	ReasonObjectNotOwned = "ObjectNotOwned"
	// ReasonRootNotOwned: an OwnershipRoot under the name of one of the revision's roots
	// exists, and it is not the one the record holds.
	ReasonRootNotOwned = "RootNotOwned"
	// ReasonFieldOwned: another manager owns a field an object of the snapshot sets.
	ReasonFieldOwned = "FieldOwned"
	// ReasonRevisionEnded: the API ended the revision's operation without activating it,
	// and the cell gave the revision up: nothing of it is written again.
	ReasonRevisionEnded = "RevisionEnded"
)

// effectReasons are the reasons of the Stalled condition the effects record.
var effectReasons = []string{ReasonSnapshotInvalid, ReasonObjectInvalid, ReasonObjectNotOwned, ReasonRootNotOwned, ReasonFieldOwned, ReasonRevisionEnded}

// ErrNotOwned is an object, or a root, that exists and does not belong to the environment's
// roots: the effects never write over it.
var ErrNotOwned = errors.New("the object exists and no root of the environment controls it")

// FieldManagerObjects is the manager that holds the fields of the objects the effects apply,
// between attempts (barrier.Writer.Apply).
const FieldManagerObjects = "loop-cell-operator-objects"

// pendingRetry is how long the effects wait for an open attempt to end before they read
// again.
const pendingRetry = 2 * time.Second

// ownershipRoots is the resource of the roots.
var ownershipRoots = schema.GroupVersionResource{Group: loopruntimev1.GroupVersion.Group, Version: loopruntimev1.GroupVersion.Version, Resource: "ownershiproots"}

// Applier runs the effects of a release's revision (§6.2): the roots of its snapshot, each on
// the environment's record with its UID before anything hangs from it, then its objects, each
// with its root as controller owner, through the barrier.
type Applier struct {
	// Client and Dynamic write through the barrier (barrier.Writer); Reader reads from the API
	// server, never from a cache.
	Client  client.Client
	Dynamic dynamic.Interface
	Reader  client.Reader
	// Writes is the barrier's record; Roots keeps the environment's roots in it.
	Writes *barrier.Store
	Roots  *roots.Store
	// Generation is the leader generation the writes are sent under.
	Generation int64
}

// Environment is the name of a release's environment in the barrier's record.
func Environment(release *loopruntimev1.EnvironmentRelease) string {
	return release.Spec.Identity.EnvironmentUID
}

func (a *Applier) writer(environment string) *barrier.Writer {
	return &barrier.Writer{Client: a.Client, Dynamic: a.Dynamic, Record: a.Writes, Environment: environment, Generation: a.Generation}
}

// Apply takes the revision of the release's intent as far as it can on this read. Every
// write is an effect of the release (WithRelease). A failure the next read may not repeat is
// an error; one it would repeat stalls the revision with the reason on the status.
func (a *Applier) Apply(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {
	ctx = WithRelease(ctx, release.UID, release.Spec.Revision)
	if stalledByEffects(release) {
		// A stalled generation has no further effect: a later pass would write what a pass
		// before the stall wrote, or go on past what stalled it, under a status that says
		// the revision does not move. The status write that stalled it may have left its
		// last attempt open (the answer to its hand back lost): that attempt ends on its
		// evidence, since no later write of the release would look for it.
		if _, err := a.endAttempts(ctx, release); errors.Is(err, barrier.ErrAttemptPending) {
			return reconcile.Result{RequeueAfter: pendingRetry}, nil
		} else if err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{}, nil
	}
	snap, err := celldelivery.ParseSnapshot(release.Spec.Snapshot)
	if err != nil {
		return a.stall(ctx, release, ReasonSnapshotInvalid, err)
	}
	env, ns := Environment(release), release.Namespace
	if err := a.Writes.Open(ctx, env, a.Generation, ns); err != nil {
		return reconcile.Result{}, err
	}
	if err := a.Roots.Open(ctx, env, ns); err != nil {
		return reconcile.Result{}, err
	}
	w := a.writer(env)
	// The attempts a pass before this one left open (its answer lost, or its resolution) end
	// on what a read of their object shows, before anything is decided on the record.
	open, err := w.ResolvePending(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}
	if len(open) > 0 {
		// An attempt with no evidence of its end may still be stored: a pass that wrote again
		// now could store a second object under its name, and the first attempt's would then
		// never end. Nothing goes until the evidence arrives.
		return reconcile.Result{RequeueAfter: pendingRetry}, nil
	}
	if why, err := a.ended(ctx, env, release); err != nil {
		return reconcile.Result{}, err
	} else if why != "" {
		return a.stall(ctx, release, ReasonRevisionEnded, errors.New(why))
	}
	components := make([]roots.Component, 0, len(snap.Roots))
	for _, r := range snap.Roots {
		components = append(components, roots.Component{Name: r.Name, Content: r.Content, GVR: ownershipRoots, RefersTo: r.RefersTo})
	}
	names, err := a.rootsOf(ctx, env, release.Spec.Revision, components)
	if err != nil {
		return reconcile.Result{}, err
	}
	owners := map[string]*loopruntimev1.OwnershipRoot{}
	for _, r := range snap.Roots {
		root, err := a.root(ctx, w, release, r, names[r.Name])
		if errors.Is(err, ErrNotOwned) {
			return a.stall(ctx, release, ReasonRootNotOwned, err)
		}
		if err != nil {
			return reconcile.Result{}, err
		}
		owners[r.Name] = root
	}
	placement, err := a.placement(ctx, env, snap, names)
	if err != nil {
		return reconcile.Result{}, err
	}
	objects, err := celldelivery.Rewrite(snap, placement)
	if err != nil {
		return a.stall(ctx, release, ReasonSnapshotInvalid, err)
	}
	for _, o := range objects {
		doc, err := json.Marshal(o.Manifest)
		if err != nil {
			return a.stall(ctx, release, ReasonObjectInvalid, err)
		}
		obj, err := celldelivery.Prepare(doc, celldelivery.Target{Namespace: ns, Identity: release.Spec.Identity})
		if err == nil {
			err = celldelivery.OwnedBy(obj, owners[o.Root])
		}
		if err != nil {
			return a.stall(ctx, release, ReasonObjectInvalid, err)
		}
		root := owners[o.Root]
		owned := barrier.Expect(func(live *unstructured.Unstructured) error { return ownedByRoot(live, root) })
		_, err = w.Apply(ctx, obj, FieldManagerObjects, owned)
		if err := a.resolve(ctx, env, err); err != nil {
			return reconcile.Result{}, err
		}
		switch {
		case errors.Is(err, ErrNotOwned):
			return a.stall(ctx, release, ReasonObjectNotOwned, err)
		case errors.Is(err, barrier.ErrFieldOwned):
			return a.stall(ctx, release, ReasonFieldOwned, err)
		case apierrors.IsInvalid(err):
			// The API server refuses the object as written: a new read does not change that.
			return a.stall(ctx, release, ReasonObjectInvalid, err)
		case errors.Is(err, barrier.ErrAttemptPending), errors.Is(err, barrier.ErrHandBackIncomplete):
			return reconcile.Result{RequeueAfter: pendingRetry}, nil
		case errors.Is(err, barrier.ErrApplyConflict):
			// The object moved since the read: read and decide again, at once.
			return reconcile.Result{RequeueAfter: nextStep}, nil
		case err != nil:
			return reconcile.Result{}, fmt.Errorf("apply %s %s/%s: %w", obj.GetKind(), ns, obj.GetName(), err)
		}
	}
	return a.restateAfter(ctx, release)
}

// restateAfter ends a pass that asks for no other: the pass may have prepared a candidate,
// which only the record names yet, and no watch event would bring the release back. The
// record's revisions go on the status, conditional on the pass's read, and the next pass
// starts at once; a release that moved since is read again by that pass, whose Settle
// restates the record first.
func (a *Applier) restateAfter(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {
	st := *release.Status.DeepCopy()
	changed, err := a.restate(ctx, release, &st)
	if err != nil || !changed {
		return reconcile.Result{}, err
	}
	err = a.RecordStatus(ctx, release, st)
	if err != nil && !errors.Is(err, barrier.ErrApplyConflict) {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: nextStep}, nil
}

// restate sets the record's confirmed and candidate revisions on st, and reports whether
// that changed st. Before the environment has a record, st is left as it is.
func (a *Applier) restate(ctx context.Context, release *loopruntimev1.EnvironmentRelease, st *loopruntimev1.EnvironmentReleaseStatus) (bool, error) {
	rec, ok, err := a.Roots.Lookup(ctx, Environment(release))
	if err != nil || !ok {
		return false, err
	}
	changed := st.ConfirmedRevision != rec.Confirmed || st.CandidateRevision != rec.Candidate
	st.ConfirmedRevision, st.CandidateRevision = rec.Confirmed, rec.Candidate
	return changed, nil
}

// root returns the OwnershipRoot of one root of the snapshot, created if need be, once the
// record holds its UID. The record gets the UID before any object hangs from the root.
//
// A root without a UID on record may already exist: its CREATE was stored and the UID never
// reached the record (the answer was lost, or the operator stopped before roots.Ready). Only
// the cell operator writes a root, and a root's spec never changes, so an OwnershipRoot under
// the root's name whose spec names this release, revision, component and content is that
// CREATE's object: its UID goes on record. Any other is ErrNotOwned.
func (a *Applier) root(ctx context.Context, w *barrier.Writer, release *loopruntimev1.EnvironmentRelease, r celldelivery.SnapshotRoot, name string) (*loopruntimev1.OwnershipRoot, error) {
	env := Environment(release)
	record, err := a.Roots.Get(ctx, env)
	if err != nil {
		return nil, err
	}
	held, ok := record.Roots[name]
	if !ok {
		return nil, fmt.Errorf("releaseapply: the record holds no root %s", name)
	}
	want := &loopruntimev1.OwnershipRoot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: release.Namespace, Labels: map[string]string{
			celldelivery.TenantIDLabel:       release.Spec.Identity.TenantID,
			celldelivery.ProjectIDLabel:      release.Spec.Identity.ProjectID,
			celldelivery.EnvironmentUIDLabel: release.Spec.Identity.EnvironmentUID,
		}},
		Spec: loopruntimev1.OwnershipRootSpec{ReleaseUID: string(release.UID), Component: r.Name, Unit: r.Unit, Content: held.Content, Revision: held.Revision},
	}
	live := &loopruntimev1.OwnershipRoot{}
	err = a.Reader.Get(ctx, client.ObjectKey{Namespace: release.Namespace, Name: name}, live)
	switch {
	case err == nil && held.UID != "":
		if live.UID != held.UID {
			return nil, fmt.Errorf("%w: root %s has UID %s, the record holds %s", ErrNotOwned, name, live.UID, held.UID)
		}
		return live, nil
	case err == nil:
		if live.Spec != want.Spec {
			return nil, fmt.Errorf("%w: root %s is for %+v, the revision's is %+v", ErrNotOwned, name, live.Spec, want.Spec)
		}
		if err := a.Roots.Ready(ctx, env, name, live.UID); err != nil {
			return nil, err
		}
		return live, nil
	case !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("read root %s: %w", name, err)
	case held.UID != "":
		// Recorded and gone: never recreated under the same name.
		return nil, fmt.Errorf("%w: root %s with UID %s is gone", ErrNotOwned, name, held.UID)
	}
	_, err = w.Create(ctx, want)
	if rerr := a.resolve(ctx, env, err); rerr != nil {
		return nil, rerr
	}
	if err != nil {
		if want.UID != "" {
			// Stored and answered, and the attempt did not reach the record: the UID goes on
			// record first, so the root never waits on a read to be adopted.
			if rerr := a.Roots.Ready(ctx, env, name, want.UID); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
		// The CREATE may be stored with no answer: the next read finds it by name.
		return nil, fmt.Errorf("create root %s: %w", name, err)
	}
	if err := a.Roots.Ready(ctx, env, name, want.UID); err != nil {
		return nil, err
	}
	return want, nil
}

// Settle is the cell's side of Requery in ApplyDesign.tla: the record's candidate is
// confirmed when the outcome the delivery agent recorded for it is Succeeded, and given up
// when it is any other, which the agent records only once the API ended the operation. Only
// a terminal outcome of that very revision moves the record; the epoch was matched by the
// API, and a revision names one operation of the environment.
//
// Settle also keeps status.confirmedRevision and status.candidateRevision on the record:
// the pass that confirms or gives the candidate up writes them as the record holds them
// after the change, and a pass that finds them behind the record (that status write failed,
// or the operator stopped before it) writes them before anything else. The step ends after
// each of those writes, so no effect a confirmation or a give up allowed goes out while the
// status differs from the record, and the status never names a revision before the record
// does. A candidate Apply prepares is named at the end of that pass (restateAfter, or the
// stall's own write).
//
// The step also ends while the spec names another revision than the candidate and the
// candidate's outcome is not recorded: the candidate holds the record until it is, and the
// agent writes the next revision only after it recorded that outcome.
func (a *Applier) Settle(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, bool, error) {
	env := Environment(release)
	rec, ok, err := a.Roots.Lookup(ctx, env)
	if err != nil {
		return reconcile.Result{}, true, err
	}
	if !ok {
		return reconcile.Result{}, false, nil
	}
	if restatesRecord(release, rec) != nil {
		return a.publishRevisions(ctx, release, rec)
	}
	candidate := rec.Candidate
	if candidate == 0 {
		return reconcile.Result{}, false, nil
	}
	if out := release.Status.CandidateOutcome; out != nil && out.Revision == candidate {
		if out.Outcome == loopruntimev1.CandidateSucceeded {
			err = a.Roots.Confirm(ctx, env, a.Generation, candidate)
		} else {
			err = a.Roots.Abandon(ctx, env, a.Generation, candidate)
		}
		if err != nil {
			return reconcile.Result{}, true, fmt.Errorf("settle candidate revision %d on its outcome %s: %w", candidate, out.Outcome, err)
		}
		// The status restates the record as it is now, never what the pass meant it to be.
		if rec, err = a.Roots.Get(ctx, env); err != nil {
			return reconcile.Result{}, true, err
		}
		return a.publishRevisions(ctx, release, rec)
	}
	// The agent records the outcome of the revision it replaces before it writes the next
	// one, and the update that records it queues the release again (ReleaseChanged).
	return reconcile.Result{}, candidate != release.Spec.Revision, nil
}

// restatesRecord is why the release's status does not restate the revisions of the
// environment's roots record, or nil.
func restatesRecord(release *loopruntimev1.EnvironmentRelease, rec roots.Record) error {
	st := release.Status
	if st.ConfirmedRevision == rec.Confirmed && st.CandidateRevision == rec.Candidate {
		return nil
	}
	return fmt.Errorf("the status names confirmed revision %d and candidate %d, the record %d and %d",
		st.ConfirmedRevision, st.CandidateRevision, rec.Confirmed, rec.Candidate)
}

// publishRevisions writes the record's confirmed and candidate revisions on the release's
// status, and ends the step: the next one starts from a fresh read.
func (a *Applier) publishRevisions(ctx context.Context, release *loopruntimev1.EnvironmentRelease, rec roots.Record) (reconcile.Result, bool, error) {
	st := *release.Status.DeepCopy()
	st.ConfirmedRevision, st.CandidateRevision = rec.Confirmed, rec.Candidate
	if err := a.RecordStatus(ctx, release, st); err != nil {
		return reconcile.Result{}, true, fmt.Errorf("restate the record's revisions on the status (confirmed %d, candidate %d): %w", rec.Confirmed, rec.Candidate, err)
	}
	return reconcile.Result{RequeueAfter: nextStep}, true, nil
}

// ended is why the spec's revision has no further effect, or "": its operation ended
// without activating it, as the agent recorded. Settle gives up a candidate before Apply
// runs, so a revision ended here is no candidate. A revision the cell prepared and gave up
// is refused further on, where the roots are prepared (the revision was prepared before).
func (a *Applier) ended(ctx context.Context, env string, release *loopruntimev1.EnvironmentRelease) (string, error) {
	revision := release.Spec.Revision
	rec, err := a.Roots.Get(ctx, env)
	if err != nil {
		return "", err
	}
	if rec.Candidate == revision || rec.Confirmed == revision {
		return "", nil
	}
	if out := release.Status.CandidateOutcome; out != nil && out.Revision == revision && out.Outcome != loopruntimev1.CandidateSucceeded {
		return fmt.Sprintf("the API ended the operation of revision %d as %s", revision, out.Outcome), nil
	}
	return "", nil
}

// rootsOf returns the root of each component of revision: those the record holds for a
// confirmed revision, which a later pass applies again and never prepares, or else those
// Prepare picks.
func (a *Applier) rootsOf(ctx context.Context, env string, revision int64, components []roots.Component) (map[string]string, error) {
	rec, err := a.Roots.Get(ctx, env)
	if err != nil {
		return nil, err
	}
	if rec.Confirmed == revision {
		return rec.Snapshots[revision], nil
	}
	names, _, err := a.Roots.Prepare(ctx, env, a.Generation, revision, components)
	if err != nil {
		// roots.ErrPreparing: another revision's candidate holds the record until it is
		// confirmed or abandoned.
		return nil, fmt.Errorf("prepare the roots of revision %d: %w", revision, err)
	}
	return names, nil
}

// placement is where the revision's roots run: each under the root the record picked for it,
// and each workload's routes leading to the confirmed revision's instance of it, or, while no
// revision of the environment holds the workload confirmed, to the revision's own. A revision
// being prepared never moves the traffic of what a confirmed one serves (#1505).
func (a *Applier) placement(ctx context.Context, env string, snap celldelivery.Snapshot, names map[string]string) (celldelivery.Placement, error) {
	rec, err := a.Roots.Get(ctx, env)
	if err != nil {
		return celldelivery.Placement{}, err
	}
	p := celldelivery.Placement{Roots: names, Serving: map[string]string{}}
	confirmed := rec.Snapshots[rec.Confirmed]
	for _, r := range snap.Roots {
		if r.Unit != loopruntimev1.OwnershipUnitWorkload {
			continue
		}
		if served, ok := confirmed[r.Name]; ok && rec.Confirmed != 0 {
			p.Serving[r.Name] = served
			continue
		}
		p.Serving[r.Name] = names[r.Name]
	}
	return p, nil
}

// ownedByRoot accepts an object whose controller is root, the root the snapshot hangs it
// from, by the UID the record holds for it. Labels say nothing of ownership: an object
// carrying the environment's labels and no such controller is not the environment's. Nor is
// one controlled by another root of the environment: that one belongs to another unit, and a
// revision being prepared never takes over what a confirmed one runs (a workload instance of
// its own has a name of its own).
func ownedByRoot(live *unstructured.Unstructured, root *loopruntimev1.OwnershipRoot) error {
	ref := metav1.GetControllerOfNoCopy(live)
	if ref != nil && ref.APIVersion == loopruntimev1.GroupVersion.String() && ref.Kind == "OwnershipRoot" &&
		ref.UID == root.UID && ref.Name == root.Name {
		return nil
	}
	return fmt.Errorf("%w: %s %s/%s is not controlled by root %s", ErrNotOwned, live.GetKind(), live.GetNamespace(), live.GetName(), root.Name)
}

// resolve ends each attempt whose definite answer err carries and whose resolution did not
// reach the record (barrier.Unresolved): only that answer ends a CREATE refused because
// another object holds its name, and no later read would find it.
func (a *Applier) resolve(ctx context.Context, env string, err error) error {
	for _, ev := range barrier.Unresolved(err) {
		if rerr := a.Writes.Resolve(ctx, env, ev); rerr != nil {
			return fmt.Errorf("resolve attempt %s on its answer (%v): %w", ev.Attempt, err, rerr)
		}
	}
	return nil
}

// stalledByEffects reports whether the release's current generation is stalled for a reason
// the effects gave.
func stalledByEffects(release *loopruntimev1.EnvironmentRelease) bool {
	c := meta.FindStatusCondition(release.Status.Conditions, loopruntimev1.TypeStalled)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == release.Generation &&
		slices.Contains(effectReasons, c.Reason)
}

// stall records that the revision cannot go on, and why, and starts nothing else.
func (a *Applier) stall(ctx context.Context, release *loopruntimev1.EnvironmentRelease, reason string, cause error) (reconcile.Result, error) {
	st := *release.Status.DeepCopy()
	// The pass may have prepared the stalled revision as the candidate: the same write
	// names it, since no other pass follows a stall.
	changed, err := a.restate(ctx, release, &st)
	if err != nil {
		return reconcile.Result{}, err
	}
	changed = setCondition(&st, release.Generation, loopruntimev1.TypeStalled, metav1.ConditionTrue, reason, cause.Error()) || changed
	changed = setCondition(&st, release.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, reason, cause.Error()) || changed
	if !changed {
		return reconcile.Result{}, nil
	}
	return reconcile.Result{}, a.RecordStatus(ctx, release, st)
}

var _ Effects = (*Applier)(nil)

// statusWriter is the writer of release's status, once the attempts a write before this one
// left open end on their evidence: an attempt of a lost answer holds the status's fields,
// and no write goes until it ends (barrier.ErrAttemptPending).
func (a *Applier) statusWriter(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (*barrier.Writer, error) {
	if err := a.Writes.Open(ctx, Environment(release), a.Generation, release.Namespace); err != nil {
		return nil, err
	}
	return a.endAttempts(ctx, release)
}

// endAttempts is the writer of release's environment once the attempts its record holds open
// end on their evidence: while one has none, ErrAttemptPending. It reads the record, and
// writes it only to end an attempt.
func (a *Applier) endAttempts(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (*barrier.Writer, error) {
	env := Environment(release)
	w := a.writer(env)
	open, err := w.ResolvePending(ctx)
	if err != nil {
		return nil, err
	}
	if len(open) > 0 {
		return nil, fmt.Errorf("status of release %s/%s: %w: %d attempts of %s have no evidence of their end yet",
			release.Namespace, release.Name, barrier.ErrAttemptPending, len(open), env)
	}
	return w, nil
}

// RecoverStatus hands back to FieldManagerStatus the entries of the release's status that
// attempts of the barrier hold, once those attempts end.
func (a *Applier) RecoverStatus(ctx context.Context, release *loopruntimev1.EnvironmentRelease) error {
	w, err := a.statusWriter(ctx, release)
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(loopruntimev1.GroupVersion.WithKind("EnvironmentRelease"))
	obj.SetNamespace(release.Namespace)
	obj.SetName(release.Name)
	err = w.HandBack(ctx, obj, FieldManagerStatus, barrier.Status(), barrier.Follows(release.UID, release.ResourceVersion))
	// A definite answer to the hand back whose resolution did not reach the record ends its
	// attempt now: the release did not move, and no later read would end it.
	if rerr := a.resolve(ctx, Environment(release), err); rerr != nil {
		return rerr
	}
	if err != nil {
		return fmt.Errorf("recover the status of release %s/%s: %w", release.Namespace, release.Name, err)
	}
	return nil
}

// RecordStatus writes the apply RecordStatus builds as an attempt of the barrier, to the
// release's status (barrier.Status), on condition that the release is still at the UID and
// resourceVersion of the read it was decided on (barrier.Follows): a status another writer
// changed since is ErrApplyConflict, and nothing is written. The fields rest with
// FieldManagerStatus once the barrier resolved the attempt. A leader the record moved past
// writes nothing: the barrier refuses its attempt.
func (a *Applier) RecordStatus(ctx context.Context, release *loopruntimev1.EnvironmentRelease, status loopruntimev1.EnvironmentReleaseStatus) error {
	apply, err := statusApply(release, status, fieldSince, loopruntimev1.EnvironmentReleaseStatusWritableSchemaVersion)
	if err != nil {
		return err
	}
	env := Environment(release)
	w, err := a.statusWriter(ctx, release)
	if err != nil {
		return err
	}
	_, err = w.Apply(ctx, apply, FieldManagerStatus, barrier.Status(), barrier.Follows(release.UID, release.ResourceVersion))
	if rerr := a.resolve(ctx, env, err); rerr != nil {
		return rerr
	}
	if err != nil {
		return fmt.Errorf("record the status of release %s/%s: %w", release.Namespace, release.Name, err)
	}
	return nil
}
