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
	// Routes tells whether the routers serve a route from the instance it leads to: no root
	// is retired before they serve the confirmed revision's routes. Nil proves nothing, so
	// nothing is retired.
	Routes RouteProbe
	// Dependents lists the dependents of a root being deleted (barrier.Verifier).
	Dependents roots.Dependents
	// RouteDeadline is how long the routers may take before the release says
	// RouteNotConverged; zero means DefaultRouteDeadline. Now is the clock it is counted on;
	// nil is time.Now.
	RouteDeadline time.Duration
	Now           func() time.Time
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
		if endedRevision(release) {
			// Its candidate was given up and the confirmed revision's content restored: what
			// the candidate made is retired from the confirmed revision's copy, as its own
			// pass would, since no pass of the confirmed revision runs while the spec names
			// the ended one.
			return a.retireConfirmed(ctx, release)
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
	components := componentsOf(snap)
	names, err := a.rootsOf(ctx, env, release.Spec.Revision, components)
	if err != nil {
		return reconcile.Result{}, err
	}
	// The candidate's copy goes to its slot before any root or object of it is written: a
	// restore after its abandonment, or after its confirmation and a later candidate, reads it.
	if rec, err := a.Roots.Get(ctx, env); err != nil {
		return reconcile.Result{}, err
	} else if rec.Candidate == release.Spec.Revision {
		if err := a.keepSnapshot(ctx, w, release, rec); errors.Is(err, ErrNotOwned) || errors.Is(err, celldelivery.ErrSnapshotInvalid) {
			return a.stall(ctx, release, ReasonSnapshotInvalid, err)
		} else if err != nil {
			return reconcile.Result{}, err
		}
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
	placement, err := a.placement(ctx, env, ns, snap, names)
	if err != nil {
		return reconcile.Result{}, err
	}
	objects, err := celldelivery.Rewrite(snap, placement)
	if err != nil {
		return a.stall(ctx, release, ReasonSnapshotInvalid, err)
	}
	if objects, err = a.deferredOnSharedRoots(ctx, release, names, objects); err != nil {
		return reconcile.Result{}, err
	}
	end, err := a.applyObjects(ctx, w, release, workloadsFirst(snap, objects), owners)
	switch {
	case err != nil:
		return reconcile.Result{}, err
	case end.stall != "":
		return a.stall(ctx, release, end.stall, end.cause)
	case end.requeue > 0:
		return reconcile.Result{RequeueAfter: end.requeue}, nil
	}
	// Every object of the revision is written: a root it reuses references what its content
	// refers to, and the record says so before anything is retired on it (roots.Store.Written).
	if err := a.Roots.Written(ctx, env, a.Generation, release.Spec.Revision, components); err != nil {
		return reconcile.Result{}, fmt.Errorf("record the pass of revision %d: %w", release.Spec.Revision, err)
	}
	// Once it is the confirmed one, its routes lead to its instances, and what no revision
	// uses is retired.
	return a.retire(ctx, release, snap, objects, placement)
}

// componentsOf is the root of each component of a snapshot, as the record keeps them.
func componentsOf(snap celldelivery.Snapshot) []roots.Component {
	components := make([]roots.Component, 0, len(snap.Roots))
	for _, r := range snap.Roots {
		components = append(components, roots.Component{Name: r.Name, Content: r.Content, GVR: ownershipRoots, RefersTo: r.RefersTo})
	}
	return components
}

// passEnd is how a write of objects ended short of writing them all: on a stall, with its
// reason and cause, or on a wait for the next read.
type passEnd struct {
	stall   string
	cause   error
	requeue time.Duration
}

// applyObjects writes objects in order, each hanging from the owner of its snapshot root,
// through the barrier, and stops at the first that does not go.
func (a *Applier) applyObjects(ctx context.Context, w *barrier.Writer, release *loopruntimev1.EnvironmentRelease, objects []celldelivery.SnapshotObject, owners map[string]*loopruntimev1.OwnershipRoot) (passEnd, error) {
	env, ns := Environment(release), release.Namespace
	for _, o := range objects {
		doc, err := json.Marshal(o.Manifest)
		if err != nil {
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil
		}
		obj, err := celldelivery.Prepare(doc, celldelivery.Target{Namespace: ns, Identity: release.Spec.Identity})
		if err == nil {
			err = celldelivery.OwnedBy(obj, owners[o.Root])
		}
		if err != nil {
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil
		}
		root := owners[o.Root]
		owned := barrier.Expect(func(live *unstructured.Unstructured) error { return ownedByRoot(live, root) })
		_, err = w.Apply(ctx, obj, FieldManagerObjects, owned)
		if err := a.resolve(ctx, env, err); err != nil {
			return passEnd{}, err
		}
		switch {
		case errors.Is(err, ErrNotOwned):
			return passEnd{stall: ReasonObjectNotOwned, cause: err}, nil
		case errors.Is(err, barrier.ErrFieldOwned):
			return passEnd{stall: ReasonFieldOwned, cause: err}, nil
		case apierrors.IsInvalid(err):
			// The API server refuses the object as written: a new read does not change that.
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil
		case errors.Is(err, barrier.ErrAttemptPending), errors.Is(err, barrier.ErrHandBackIncomplete):
			return passEnd{requeue: pendingRetry}, nil
		case errors.Is(err, barrier.ErrApplyConflict):
			// The object moved since the read: read and decide again, at once.
			return passEnd{requeue: nextStep}, nil
		case err != nil:
			return passEnd{}, fmt.Errorf("apply %s %s/%s: %w", obj.GetKind(), ns, obj.GetName(), err)
		}
	}
	return passEnd{}, nil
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
// The step ends after the record changed, and while the spec names another revision than
// the candidate and the candidate's outcome is not recorded: the candidate holds the record
// until it is, and the agent writes the next revision only after it recorded that outcome.
func (a *Applier) Settle(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, bool, error) {
	env := Environment(release)
	rec, ok, err := a.Roots.Lookup(ctx, env)
	if err != nil {
		return reconcile.Result{}, true, err
	}
	candidate := rec.Candidate
	if !ok || candidate == 0 {
		return reconcile.Result{}, false, nil
	}
	if out := release.Status.CandidateOutcome; out != nil && out.Revision == candidate {
		// Confirm writes the objects the candidate deferred on the roots it shares with the
		// confirmed revision, and Abandon writes the confirmed revision's back there, before
		// the record moves. A refused confirmation (ErrConfirmRefused, Stalled) is retried
		// with the controller's backoff: the API activated the candidate, so it is never
		// given up for it (ApplyDesign.tla NoAbandonedActivation).
		if out.Outcome == loopruntimev1.CandidateSucceeded {
			err = a.Confirm(ctx, release, candidate)
		} else {
			err = a.Abandon(ctx, release, candidate)
		}
		if err != nil {
			return reconcile.Result{}, true, fmt.Errorf("settle candidate revision %d on its outcome %s: %w", candidate, out.Outcome, err)
		}
		return reconcile.Result{RequeueAfter: nextStep}, true, nil
	}
	// The agent records the outcome of the revision it replaces before it writes the next
	// one, and the update that records it queues the release again (ReleaseChanged).
	return reconcile.Result{}, candidate != release.Spec.Revision, nil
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
//
// A route names the serving instance's revision Middleware only if the namespace holds it
// when the route is written: a workload's own instance gets it in the same pass, before the
// routes (workloadsFirst); another one has it only if the revision it was created for put it
// there, which a revision the API rendered before the Middleware, or one of a workload that
// scaled to zero, did not.
func (a *Applier) placement(ctx context.Context, env, ns string, snap celldelivery.Snapshot, names map[string]string) (celldelivery.Placement, error) {
	rec, err := a.Roots.Get(ctx, env)
	if err != nil {
		return celldelivery.Placement{}, err
	}
	p := celldelivery.Placement{Roots: names, Serving: map[string]string{}, Revisions: map[string]int64{},
		Unrevisioned: map[string]bool{}}
	confirmed := rec.Snapshots[rec.Confirmed]
	revisionMiddleware := map[string]string{}
	for _, o := range snap.Objects {
		if o.Manifest["kind"] == "Middleware" {
			name, _, _ := unstructured.NestedString(o.Manifest, "metadata", "name")
			revisionMiddleware[o.Root] = name
		}
	}
	for _, r := range snap.Roots {
		if r.Unit != loopruntimev1.OwnershipUnitWorkload {
			continue
		}
		if served, ok := confirmed[r.Name]; ok && rec.Confirmed != 0 {
			p.Serving[r.Name] = served
		} else {
			p.Serving[r.Name] = names[r.Name]
		}
		for _, root := range []string{names[r.Name], p.Serving[r.Name]} {
			p.Revisions[root] = rec.Roots[root].Revision
		}
		base, held := revisionMiddleware[r.Name]
		if !held || p.Serving[r.Name] == names[r.Name] {
			continue
		}
		mw := &unstructured.Unstructured{}
		mw.SetGroupVersionKind(revisionMiddlewareKind)
		err := a.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: celldelivery.InstanceName(base, p.Serving[r.Name])}, mw)
		switch {
		case apierrors.IsNotFound(err):
			p.Unrevisioned[p.Serving[r.Name]] = true
		case err != nil:
			return celldelivery.Placement{}, fmt.Errorf("read the revision Middleware of the serving instance of %s: %w", r.Name, err)
		}
	}
	return p, nil
}

// revisionMiddlewareKind is the kind of a workload's revision Middleware.
var revisionMiddlewareKind = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}

// workloadsFirst orders the objects of a pass so the workload roots' objects come before the
// others, each group in the order Rewrite gave: a route is written after the revision
// Middleware of the instance it leads to, which Traefik needs to find, or it disables the
// router.
func workloadsFirst(snap celldelivery.Snapshot, objects []celldelivery.SnapshotObject) []celldelivery.SnapshotObject {
	unit := map[string]loopruntimev1.OwnershipUnit{}
	for _, r := range snap.Roots {
		unit[r.Name] = r.Unit
	}
	ordered := make([]celldelivery.SnapshotObject, 0, len(objects))
	for _, workloads := range []bool{true, false} {
		for _, o := range objects {
			if (unit[o.Root] == loopruntimev1.OwnershipUnitWorkload) == workloads {
				ordered = append(ordered, o)
			}
		}
	}
	return ordered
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
// endedRevision tells whether the generation stalled because its revision's operation ended
// without activating it.
func endedRevision(release *loopruntimev1.EnvironmentRelease) bool {
	c := meta.FindStatusCondition(release.Status.Conditions, loopruntimev1.TypeStalled)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == release.Generation &&
		c.Reason == ReasonRevisionEnded
}

func stalledByEffects(release *loopruntimev1.EnvironmentRelease) bool {
	c := meta.FindStatusCondition(release.Status.Conditions, loopruntimev1.TypeStalled)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == release.Generation &&
		slices.Contains(effectReasons, c.Reason)
}

// stall records that the revision cannot go on, and why, and starts nothing else.
func (a *Applier) stall(ctx context.Context, release *loopruntimev1.EnvironmentRelease, reason string, cause error) (reconcile.Result, error) {
	st := *release.Status.DeepCopy()
	changed := setCondition(&st, release.Generation, loopruntimev1.TypeStalled, metav1.ConditionTrue, reason, cause.Error())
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
