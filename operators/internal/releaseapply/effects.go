// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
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
	// ReasonAboveOperatorLevel: the snapshot requires an operator level above this
	// operator's (celldelivery.OperatorLevel), such as a canary, which it does not run.
	ReasonAboveOperatorLevel = "AboveOperatorLevel"
)

// effectReasons are the reasons of the Stalled condition the effects record.
var effectReasons = []string{ReasonSnapshotInvalid, ReasonObjectInvalid, ReasonObjectNotOwned, ReasonRootNotOwned, ReasonFieldOwned, ReasonRevisionEnded}

// ErrNotOwned is an object, or a root, that exists and does not belong to the environment's
// roots: the effects never write over it.
var ErrNotOwned = errors.New("the object exists and no root of the environment controls it")

// ErrRecordNamespaces: the environment's record holds other namespaces than its registration
// authorizes. The record's namespaces are fixed when it opens, and the absence proof lists only
// those, so the effects write nothing in the environment rather than in a namespace off it.
var ErrRecordNamespaces = errors.New("the environment's record holds other namespaces than its registration authorizes")

// ErrNotRegistered: the release's environment has no single registration in the cell that
// authorizes the release's namespace.
var ErrNotRegistered = errors.New("the release's environment is not registered for its namespace")

// FieldManagerObjects is the manager that holds the fields of the objects the effects apply,
// between attempts (barrier.Writer.Apply).
const FieldManagerObjects = "loop-cell-operator-objects"

// registrationRetry is how long the effects wait for the registration to authorize the
// environment's namespaces before they read it again.
const registrationRetry = 10 * time.Second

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
	// Generation is the leader generation the writes are sent under: the one
	// barrier.Generations.Next gave this leader when it acquired leadership.
	Generation int64
	// Rules decide the health of the components of a role, over the replica rule of the roles
	// health.Evaluate decides. A component of a role with no rule is Unknown, and its release
	// is never Ready.
	Rules map[health.Role]ComponentRule
	// Routes proves the routes of servers (B27). Without it no server is Ready.
	Routes RouteProver
	// Operator is the subject the hold of each namespace of an environment binds: the
	// identity the operator writes as.
	Operator rbacv1.Subject
	// Events reports on a release the attempts that hold it. Its status cannot say so: the
	// status write is itself fenced until those attempts end.
	Events events.EventRecorder
	// RouteConvergence tells whether the routers serve a route from the instance it leads to: no root
	// is retired before they serve the confirmed revision's routes. Nil proves nothing, so
	// nothing is retired.
	RouteConvergence RouteServing
	// Dependents lists the dependents of a root being deleted (barrier.Verifier).
	Dependents roots.Dependents
	// PreviewPort is the routers' container port of their preview entry point, which a
	// candidate's own instance is proven through (#1967): while the confirmed instance
	// serves the stable routes, each pass writes a preview twin of each of them that leads to
	// the candidate's instance (celldelivery.PreviewTwins), and the prober asks it on this
	// port. Empty writes no twin, and a candidate's route is proven only once it serves the
	// stable routes. PreviewTLSOption and RouterNamespace name the TLSOption the twins
	// terminate TLS with, a TLSOption of the routers' namespace.
	PreviewPort      string
	PreviewTLSOption string
	RouterNamespace  string
	// RouteDeadline is how long the routers may take before the release says
	// RouteNotConverged; zero means DefaultRouteDeadline. Now is the clock it is counted on;
	// nil is time.Now.
	RouteDeadline time.Duration
	Now           func() time.Time
	// Scale certifies the scale chain of each workload the canonical ScaledObject scales: its
	// pause, in a revision that pauses it, and its floor otherwise. Nil certifies nothing, so
	// such a workload is never Ready nor Paused.
	Scale ScaleCertifier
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
		// Once its candidate is given up (its operation ended, or the API failed it on the
		// stall) and the confirmed revision's content restored, what the candidate made is
		// retired from the confirmed revision's copy, as its own pass would, since no pass of
		// the confirmed revision runs while the spec names the stalled one. While it is still
		// the candidate, retireConfirmed retires nothing.
		return a.retireConfirmed(ctx, release)
	}
	canonical, err := cellapi.DecodeStoredSnapshot(release.Spec.Snapshot)
	if err != nil {
		return a.stall(ctx, release, ReasonSnapshotInvalid, err)
	}
	snap, err := celldelivery.ParseSnapshot(canonical)
	if err != nil {
		return a.stall(ctx, release, ReasonSnapshotInvalid, err)
	}
	// An operator below the level a snapshot requires does not act on it (formal/delivery/
	// OperatorUpgrade.tla, CheckRequired). The agent refuses such a command; a release
	// written before it did, or by another writer, stalls here before any effect, where the
	// operator used to apply it and leave the canary's component Unknown for good.
	required, err := celldelivery.RequiredOperatorLevel(canonical)
	if err != nil {
		return a.stall(ctx, release, ReasonSnapshotInvalid, err)
	}
	if required > celldelivery.OperatorLevel {
		return a.stall(ctx, release, ReasonAboveOperatorLevel, fmt.Errorf(
			"the snapshot requires operator level %d, which runs a canary, and this cell's operator runs level %d", required, celldelivery.OperatorLevel))
	}
	// Each long-running component is one entry of status.components, which the CRD bounds and
	// keys by name: a revision that does not fit could never record its health.
	if err := certifiable(snap); err != nil {
		return a.stall(ctx, release, ReasonSnapshotInvalid, err)
	}
	env, ns := Environment(release), release.Namespace
	namespaces, err := a.namespacesOf(ctx, release)
	if err != nil {
		return reconcile.Result{}, err
	}
	if len(namespaces) == 0 {
		// The registration authorizes no namespace yet (the tenant controller writes it
		// before the namespaces), or only carries the tombstone: nothing opens.
		return reconcile.Result{RequeueAfter: registrationRetry}, nil
	}
	if err := a.open(ctx, env, namespaces); err != nil {
		return reconcile.Result{}, err
	}
	if err := a.Roots.Open(ctx, env, ns); err != nil {
		return reconcile.Result{}, err
	}
	w := a.writer(env)
	// The attempts a pass before this one left open (its answer lost, or its resolution) end
	// on what a read of their object shows, before anything is decided on the record.
	open, err := a.openAttempts(ctx, release, env, w)
	if err != nil {
		return reconcile.Result{}, err
	}
	if len(open) > 0 {
		// An attempt with no evidence of its end may still be stored: a pass that wrote again
		// now could store a second object under its name, and the first attempt's would then
		// never end. Nothing goes until the evidence arrives.
		return reconcile.Result{RequeueAfter: pendingRetry}, nil
	}
	// A dependent condemned on record, by this generation or an older one, goes before any
	// write: no apply keeps its UID (barrier.ErrCondemned), and its autoscaler, if it is a
	// ScaledObject, may write the replicas until it is gone.
	if left, err := w.FinishCondemned(ctx); err != nil {
		return reconcile.Result{}, err
	} else if len(left) > 0 {
		return reconcile.Result{RequeueAfter: pendingRetry}, nil
	}
	if why, err := a.ended(ctx, env, release); err != nil {
		return reconcile.Result{}, err
	} else if why != "" {
		if res, err := a.stall(ctx, release, ReasonRevisionEnded, errors.New(why)); err != nil {
			return res, err
		}
		// The passes of the ended revision retire what its candidate made (retireConfirmed),
		// and the status write raises no event that would start the next one.
		return reconcile.Result{RequeueAfter: nextStep}, nil
	}
	// The hold is what the absence proof stands on: every namespace has it before the first
	// write the proof has to account for, and a record a pass before this one opened without
	// it gets it here first (backfill).
	if err := w.HoldAll(ctx, namespaces, a.Operator); err != nil {
		return reconcile.Result{}, err
	}
	// The platform Services a route may lead to are there before any route of the revision.
	if err := a.platformServices(ctx, w, release); errors.Is(err, ErrPlatformServiceTaken) {
		return a.stall(ctx, release, ReasonObjectNotOwned, err)
	} else if err != nil {
		return reconcile.Result{}, err
	}
	components := rootComponentsOf(snap)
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
	placement, rec, err := a.placement(ctx, env, ns, snap, names)
	if err != nil {
		return reconcile.Result{}, err
	}
	objects, err := celldelivery.Rewrite(snap, placement)
	if err != nil {
		return a.stall(ctx, release, ReasonSnapshotInvalid, err)
	}
	if a.PreviewPort != "" {
		twins, err := celldelivery.PreviewTwins(snap, placement, celldelivery.PreviewOptions{RouterNamespace: a.RouterNamespace, TLSOption: a.PreviewTLSOption})
		if err != nil {
			return a.stall(ctx, release, ReasonSnapshotInvalid, err)
		}
		objects = append(objects, twins...)
	}
	// The Deployment each ScaledObject scales, by the instance names the cell applies them
	// under: the snapshot's own names are not the ones in the cell.
	scaled := celldelivery.Snapshot{Roots: snap.Roots, Objects: objects}.ScaledDeployments()
	end, applied, err := a.applyObjects(ctx, w, release, scaled, workloadsFirst(snap, objects), owners)
	switch {
	case err != nil:
		return reconcile.Result{}, err
	case end.stall != "":
		return a.stall(ctx, release, end.stall, end.cause)
	case end.requeue > 0:
		return reconcile.Result{RequeueAfter: end.requeue}, nil
	}
	// What the revision does not declare under its roots goes now, after its own objects are
	// written. A pass that deleted something certifies nothing: the next one applies again,
	// once the deletions ended.
	n, err := a.pruneRoots(ctx, w, ns, owners, objects, holdRouteObjects, nil)
	if errors.Is(err, barrier.ErrNotDependent) {
		return a.stall(ctx, release, ReasonObjectNotOwned, err)
	} else if err != nil {
		return reconcile.Result{}, err
	} else if n > 0 {
		return reconcile.Result{RequeueAfter: pendingRetry}, nil
	}
	// Every object of the revision is written: a root it reuses references what its content
	// refers to, and the record says so before anything is retired on it (roots.Store.Written).
	if err := a.Roots.Written(ctx, env, a.Generation, release.Spec.Revision, components); err != nil {
		return reconcile.Result{}, fmt.Errorf("record the pass of revision %d: %w", release.Spec.Revision, err)
	}
	// Every object of the revision is applied: its health decides whether it is Ready.
	long, err := componentsOf(release, snap, owners, applied, objects, placement, rec, a.PreviewPort)
	if err != nil {
		return reconcile.Result{}, err
	}
	certified, err := a.certify(ctx, release, long, len(snap.Roots) == 0)
	if err != nil {
		return certified, err
	}
	// The certification may have written the status, so the retirement's own status write
	// follows a fresh read; a release whose spec moved since the pass read it is the next
	// pass's to retire on.
	current, err := a.sameSpec(ctx, release)
	if err != nil || current == nil {
		return certified, err
	}
	// Once it is the confirmed one, its routes lead to its instances, and what no revision
	// uses is retired.
	retired, err := a.retire(ctx, current, snap, objects, placement)
	if err != nil {
		return retired, err
	}
	return sooner(certified, retired), nil
}

// leaveReplicas prepares the replicas of a Deployment as celldelivery.LeaveReplicasToTheAutoscaler
// decides on the live one: left to the autoscaler that set them, of a ScaledObject of the root
// (scaled, by root) or of a candidate being given up, so a write of the root leaves them to it.
// The write and its dry run prepare the object the same way.
func (a *Applier) leaveReplicas(ctx context.Context, obj *unstructured.Unstructured, root string, scaled map[string]string) error {
	if obj.GetKind() != "Deployment" {
		return nil
	}
	live := &appsv1.Deployment{}
	switch err := a.Reader.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: obj.GetName()}, live); {
	case apierrors.IsNotFound(err):
		live = nil
	case err != nil:
		return fmt.Errorf("read deployment %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	celldelivery.LeaveReplicasToTheAutoscaler(obj, root, scaled, live)
	return nil
}

// prepared is a snapshot object as the cell writes it: in the release's namespace, with its
// identity, and hanging from the owner of its root.
func (a *Applier) prepared(release *loopruntimev1.EnvironmentRelease, o celldelivery.SnapshotObject, owners map[string]*loopruntimev1.OwnershipRoot) (*unstructured.Unstructured, error) {
	doc, err := json.Marshal(o.Manifest)
	if err != nil {
		return nil, err
	}
	obj, err := celldelivery.Prepare(doc, celldelivery.Target{Namespace: release.Namespace, Identity: release.Spec.Identity})
	if err != nil {
		return nil, err
	}
	if err := celldelivery.OwnedBy(obj, owners[o.Root]); err != nil {
		return nil, err
	}
	return obj, nil
}

// rootComponentsOf is the root of each component of a snapshot, as the record keeps them.
func rootComponentsOf(snap celldelivery.Snapshot) []roots.Component {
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
// through the barrier, and stops at the first that does not go. A Deployment a ScaledObject
// scales (scaled, by root) keeps the replicas the autoscaler set. It returns the objects it
// wrote, by root.
func (a *Applier) applyObjects(ctx context.Context, w *barrier.Writer, release *loopruntimev1.EnvironmentRelease, scaled map[string]string, objects []celldelivery.SnapshotObject, owners map[string]*loopruntimev1.OwnershipRoot) (passEnd, map[string][]*unstructured.Unstructured, error) {
	env, ns := Environment(release), release.Namespace
	applied := map[string][]*unstructured.Unstructured{}
	for _, o := range objects {
		doc, err := json.Marshal(o.Manifest)
		if err != nil {
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil, nil
		}
		obj, err := celldelivery.Prepare(doc, celldelivery.Target{Namespace: ns, Identity: release.Spec.Identity})
		if err == nil {
			err = celldelivery.OwnedBy(obj, owners[o.Root])
		}
		if err != nil {
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil, nil
		}
		// A root the canonical ScaledObject scales is created by the scale chain, paused from
		// its CREATE when the revision pauses it (scalebounds.Chain.CreateRoot).
		switch created, err := a.createRoot(ctx, w, release, obj, o, objects, scaled, owners); {
		case errors.Is(err, errObjectInvalid), apierrors.IsInvalid(err):
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil, nil
		case errors.Is(err, barrier.ErrAttemptPending):
			return passEnd{requeue: pendingRetry}, nil, nil
		case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
			// Another write took the name since the read: read and decide again, at once.
			return passEnd{requeue: nextStep}, nil, nil
		case err != nil:
			return passEnd{}, nil, err
		case created:
			applied[o.Root] = append(applied[o.Root], obj)
			continue
		}
		_, declared, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "replicas")
		if err := a.leaveReplicas(ctx, obj, o.Root, scaled); err != nil {
			return passEnd{}, nil, err
		}
		applied[o.Root] = append(applied[o.Root], obj.DeepCopy())
		root := owners[o.Root]
		// Replicas the apply keeps from its own read hold only on the read the apply is
		// conditional on: a scale written in between is the autoscaler's, and the apply must
		// read and decide again rather than take it back.
		kept, keeps, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
		keeps = keeps && !declared && obj.GetKind() == "Deployment"
		owned := barrier.Expect(func(live *unstructured.Unstructured) error {
			if err := a.ownedOrTaken(ctx, live, root); err != nil || !keeps {
				return err
			}
			dep := &appsv1.Deployment{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(live.Object, dep); err != nil {
				return err
			}
			if err := celldelivery.KeepsReplicas(dep, kept); err != nil {
				return fmt.Errorf("%w: %w", barrier.ErrApplyConflict, err)
			}
			return nil
		})
		_, err = w.Apply(ctx, obj, FieldManagerObjects, owned)
		if err := a.resolve(ctx, env, err); err != nil {
			return passEnd{}, nil, err
		}
		switch {
		case errors.Is(err, ErrNotOwned):
			return passEnd{stall: ReasonObjectNotOwned, cause: err}, nil, nil
		case errors.Is(err, barrier.ErrFieldOwned):
			return passEnd{stall: ReasonFieldOwned, cause: err}, nil, nil
		case apierrors.IsInvalid(err):
			// The API server refuses the object as written: a new read does not change that.
			return passEnd{stall: ReasonObjectInvalid, cause: err}, nil, nil
		case errors.Is(err, barrier.ErrAttemptPending), errors.Is(err, barrier.ErrHandBackIncomplete):
			return passEnd{requeue: pendingRetry}, nil, nil
		case errors.Is(err, barrier.ErrApplyConflict):
			// The object moved since the read: read and decide again, at once.
			return passEnd{requeue: nextStep}, nil, nil
		case err != nil:
			return passEnd{}, nil, fmt.Errorf("apply %s %s/%s: %w", obj.GetKind(), ns, obj.GetName(), err)
		}
	}
	return passEnd{}, applied, nil
}

// restateAfter ends a pass that certifies no component and asks for no other: the pass may
// have prepared a candidate,
// which only the record names yet, and no watch event would bring the release back. The
// record's revisions go on the status, conditional on the pass's read, and the next pass
// starts at once. A release that moved since refuses the write: like an object write that
// conflicts, the pass ends and the next one reads it again at once, and restates the record
// first, in Settle.
//
// No attempt is open here. Apply ends its pass with pendingRetry before any write while the
// record holds an open attempt (the openAttempts check after Roots.Open), and every write of
// the pass after it ends its own attempt or fails the pass before restateAfter. So, unlike
// Settle's restatement, this write never meets barrier.ErrAttemptPending. A hand back that
// does not finish is an error the controller retries with backoff, as certify's write is.
func (a *Applier) restateAfter(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, error) {
	st := *release.Status.DeepCopy()
	changed, err := a.restate(ctx, release, &st)
	if err != nil || !changed {
		return reconcile.Result{}, err
	}
	switch err := a.RecordStatus(ctx, release, st); {
	case errors.Is(err, barrier.ErrApplyConflict):
		return reconcile.Result{RequeueAfter: nextStep}, nil
	case err != nil:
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
// does. A candidate Apply prepares is named at the end of that pass: in the status write of
// certify, in restateAfter when no component is there to certify, or in the stall's own write.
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
	owners, foreign := foreignRevisionOwners(release)
	switch {
	case len(owners) > 0 && release.DeletionTimestamp != nil:
		// A release being deleted is not held for them: its Deleting status goes out, and
		// nothing restates the record over another manager's fields.
		return reconcile.Result{}, false, nil
	case len(owners) > 0:
		return a.refuseForeignRevisions(ctx, release, owners, foreign)
	case meta.FindStatusCondition(release.Status.Conditions, TypeRevisionFieldsOwned) != nil:
		return a.publishRevisions(ctx, release, rec)
	}
	if restatesRecord(release, rec) != nil {
		return a.publishRevisions(ctx, release, rec)
	}
	// A release being deleted confirms and gives up nothing: its status still restates the
	// record above, so its last status names what the record holds.
	if release.DeletionTimestamp != nil {
		return reconcile.Result{}, false, nil
	}
	candidate := rec.Candidate
	if candidate == 0 {
		return reconcile.Result{}, false, nil
	}
	if out := release.Status.CandidateOutcome; out != nil && out.Revision == candidate {
		// Confirm writes the candidate's objects on the roots it shares with the confirmed
		// revision once more, and Abandon writes the confirmed revision's back there and
		// deletes what only the candidate put there, before the record moves. A refused confirmation (ErrConfirmRefused, Stalled) is retried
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
		// The status restates the record as it is now, never what the pass meant it to be, over
		// the release as it is now: Confirm and Abandon write its status (a stall, or the end
		// of one), and an apply over the copy read before would conflict, or bring back the
		// condition they removed.
		if rec, err = a.Roots.Get(ctx, env); err != nil {
			return reconcile.Result{}, true, err
		}
		live := &loopruntimev1.EnvironmentRelease{}
		if err := a.Reader.Get(ctx, client.ObjectKeyFromObject(release), live); err != nil {
			return reconcile.Result{}, true, fmt.Errorf("read release %s/%s again after settling candidate revision %d: %w", release.Namespace, release.Name, candidate, err)
		}
		return a.publishRevisions(ctx, live, rec)
	}
	// The agent records the outcome of the revision it replaces before it writes the next
	// one, and the update that records it queues the release again (ReleaseChanged).
	return reconcile.Result{}, candidate != release.Spec.Revision, nil
}

// ErrRevisionFieldsOwned is a pass over a release whose status.confirmedRevision or
// status.candidateRevision another field manager owns: the operator cannot restate the record
// over it, so it writes nothing else and fails, and the controller's backoff spaces the
// passes until that manager's fields are gone.
var ErrRevisionFieldsOwned = errors.New("another field manager owns a revision the status restates from the roots record")

// TypeRevisionFieldsOwned is the condition a release carries while another field manager
// owns one of its restated revisions; its message names the managers and the fields. The
// pass that finds them gone removes it, in the write that restates the record.
const TypeRevisionFieldsOwned = "RevisionFieldsOwned"

// ReasonForeignFieldManager is the reason of TypeRevisionFieldsOwned.
const ReasonForeignFieldManager = "ForeignFieldManager"

// foreignRevisionOwners returns the managers of the release's status, other than the
// operator's status manager, that own confirmedRevision or candidateRevision, and which of
// the two they own. The reconciler hands back the entries of the operator's attempts before
// Settle runs (RecoverStatus), so none is left to read here.
func foreignRevisionOwners(release *loopruntimev1.EnvironmentRelease) ([]string, map[string]bool) {
	var owners []string
	foreign := map[string]bool{}
	for _, e := range release.ManagedFields {
		if e.Subresource != "status" || e.FieldsV1 == nil || e.Manager == FieldManagerStatus {
			continue
		}
		var fields struct {
			Status map[string]json.RawMessage `json:"f:status"`
		}
		if err := json.Unmarshal(e.FieldsV1.Raw, &fields); err != nil {
			// An entry the API server wrote is valid JSON; one that is not owns nothing readable.
			continue
		}
		owned := false
		for _, field := range projectionFields {
			if _, ok := fields.Status["f:"+field]; ok {
				foreign[field], owned = true, true
			}
		}
		if owned {
			owners = append(owners, e.Manager)
		}
	}
	return owners, foreign
}

// ownsRevision reports whether the operator's status manager owns field of the release's
// status.
func ownsRevision(release *loopruntimev1.EnvironmentRelease, field string) bool {
	for _, e := range release.ManagedFields {
		if e.Subresource != "status" || e.FieldsV1 == nil || e.Manager != FieldManagerStatus {
			continue
		}
		var fields struct {
			Status map[string]json.RawMessage `json:"f:status"`
		}
		if json.Unmarshal(e.FieldsV1.Raw, &fields) == nil {
			if _, ok := fields.Status["f:"+field]; ok {
				return true
			}
		}
	}
	return false
}

// refuseForeignRevisions sets TypeRevisionFieldsOwned on the release, naming the managers
// and the fields they own, and fails the pass with ErrRevisionFieldsOwned. The condition's
// write sends neither of those fields, so it cannot conflict with their managers, and keeps
// the revision the operator still owns alone as it is. It is skipped once the condition
// already says so: a pass that repeats writes nothing.
func (a *Applier) refuseForeignRevisions(ctx context.Context, release *loopruntimev1.EnvironmentRelease, owners []string, foreign map[string]bool) (reconcile.Result, bool, error) {
	var fields []string
	for _, field := range projectionFields {
		if foreign[field] {
			fields = append(fields, "status."+field)
		}
	}
	msg := fmt.Sprintf("%s owned by %s: only %s writes them, as the roots record holds them; remove that manager's write",
		strings.Join(fields, " and "), strings.Join(owners, ", "), FieldManagerStatus)
	st := *release.Status.DeepCopy()
	if foreign["confirmedRevision"] {
		st.ConfirmedRevision = 0
	}
	if foreign["candidateRevision"] {
		st.CandidateRevision = 0
	}
	if setCondition(&st, release.Generation, TypeRevisionFieldsOwned, metav1.ConditionTrue, ReasonForeignFieldManager, msg) {
		if err := a.RecordStatus(ctx, release, st); err != nil {
			return reconcile.Result{}, true, fmt.Errorf("record that %s own the restated revisions of release %s/%s: %w",
				strings.Join(owners, ", "), release.Namespace, release.Name, err)
		}
	}
	return reconcile.Result{}, true, fmt.Errorf("release %s/%s: %w: %s", release.Namespace, release.Name, ErrRevisionFieldsOwned, msg)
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
	// No other manager owns the two fields now (Settle checked): the same write ends the
	// condition that said one did.
	meta.RemoveStatusCondition(&st.Conditions, TypeRevisionFieldsOwned)
	// An apply removes only a field its manager owns. A revision the record no longer holds,
	// left on the status with no manager (that manager's entry was removed), would outlast
	// every write that omits it: this write takes it as it is, and the next one, which owns
	// it, removes it.
	sent := map[string]*int64{"confirmedRevision": &st.ConfirmedRevision, "candidateRevision": &st.CandidateRevision}
	held := map[string]int64{"confirmedRevision": release.Status.ConfirmedRevision, "candidateRevision": release.Status.CandidateRevision}
	for _, field := range projectionFields {
		if *sent[field] == 0 && held[field] != 0 && !ownsRevision(release, field) {
			*sent[field] = held[field]
		}
	}
	err := a.RecordStatus(ctx, release, st)
	switch {
	case errors.Is(err, barrier.ErrAttemptPending), errors.Is(err, barrier.ErrHandBackIncomplete):
		// An attempt of a pass before still holds the namespace: the restatement waits for it
		// to end, as an effect does, and nothing else goes out meanwhile.
		return reconcile.Result{RequeueAfter: pendingRetry}, true, nil
	case err != nil:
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
//
// A route names the serving instance's revision Middleware only if the namespace holds it
// when the route is written: a workload's own instance gets it in the same pass, before the
// routes (workloadsFirst); another one has it only if the revision it was created for put it
// there, which a revision the API rendered before the Middleware, or one of a workload that
// scaled to zero, did not.
func (a *Applier) placement(ctx context.Context, env, ns string, snap celldelivery.Snapshot, names map[string]string) (celldelivery.Placement, roots.Record, error) {
	rec, err := a.Roots.Get(ctx, env)
	if err != nil {
		return celldelivery.Placement{}, roots.Record{}, err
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
		// The revision each instance was created for is the value its revision Middleware
		// carries in RevisionHeader.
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
			return celldelivery.Placement{}, roots.Record{}, fmt.Errorf("read the revision Middleware of the serving instance of %s: %w", r.Name, err)
		}
	}
	return p, rec, nil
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

// ownedOrTaken is ownedByRoot, but for a Certificate a routes or domain root of the same
// release controls and root, a component root, declares: root takes it (#2055). A revision
// rendered before the API hung each Certificate from the app's component root left it on its
// routes or domain root, and the cell keeps a Certificate's name from one revision to the
// next, since a new one would issue the certificate again. The apply that follows is
// conditional on this read, and the field manager that wrote the old owner reference writes
// the new one in its place, so the Certificate ends with the component root as its one
// owner. A component root is shared by every revision of its app and retires only with the
// app's component, so a candidate given up leaves the Certificate with a root that stays.
func (a *Applier) ownedOrTaken(ctx context.Context, live *unstructured.Unstructured, root *loopruntimev1.OwnershipRoot) error {
	owned := ownedByRoot(live, root)
	if owned == nil || root.Spec.Unit != loopruntimev1.OwnershipUnitComponent || live.GroupVersionKind().GroupKind() != certificateKind {
		return owned
	}
	ref := metav1.GetControllerOfNoCopy(live)
	if ref == nil || ref.APIVersion != loopruntimev1.GroupVersion.String() || ref.Kind != "OwnershipRoot" {
		return owned
	}
	from := &loopruntimev1.OwnershipRoot{}
	switch err := a.Reader.Get(ctx, client.ObjectKey{Namespace: live.GetNamespace(), Name: ref.Name}, from); {
	case apierrors.IsNotFound(err):
		return owned
	case err != nil:
		return fmt.Errorf("read root %s/%s, the controller of %s %s: %w", live.GetNamespace(), ref.Name, live.GetKind(), live.GetName(), err)
	}
	if from.UID != ref.UID || from.Spec.ReleaseUID != root.Spec.ReleaseUID ||
		(from.Spec.Unit != loopruntimev1.OwnershipUnitRoutes && from.Spec.Unit != loopruntimev1.OwnershipUnitDomain) {
		return owned
	}
	return nil
}

// certificateKind is cert-manager's Certificate, whose name the cell keeps across roots.
var certificateKind = schema.GroupKind{Group: "cert-manager.io", Kind: "Certificate"}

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
// ReasonAttemptPending is the reason of the Event that names the barrier attempts a release
// waits on.
const ReasonAttemptPending = "AttemptPending"

// eventNoteLimit is the most an Event's note holds (events.k8s.io/v1): a longer one is refused,
// and the wait would go unreported exactly when many attempts hold the release.
const eventNoteLimit = 1024

// openAttempts ends the attempts of env that have evidence of their end and returns the others,
// which it reports on release: every pass that waits says what it waits for, since a wait no
// one sees is a release that stops for good without a word (#1246).
func (a *Applier) openAttempts(ctx context.Context, release *loopruntimev1.EnvironmentRelease, env string, w *barrier.Writer) ([]barrier.OpenAttempt, error) {
	open, err := w.ResolvePending(ctx)
	if err != nil {
		return nil, err
	}
	if len(open) > 0 {
		a.reportPending(ctx, release, env, open)
	}
	return open, nil
}

// reportPending logs and reports on release the attempts of its environment that have no
// evidence of their end, with what each lacks. The log names them all; the Event names as many
// as its note holds, and how many there are.
func (a *Applier) reportPending(ctx context.Context, release *loopruntimev1.EnvironmentRelease, env string, open []barrier.OpenAttempt) {
	waits := make([]string, 0, len(open))
	for _, o := range open {
		waits = append(waits, fmt.Sprintf("%s (%s %s/%s %s/%s: %s)", o.ID, o.Verb, o.Group, o.Resource, o.Namespace, o.Name, o.Missing))
	}
	log.FromContext(ctx).Info("waiting for barrier attempts to end", "environment", env, "attempts", waits)
	a.Events.Eventf(release, nil, corev1.EventTypeWarning, ReasonAttemptPending, "Apply", "%s", pendingNote(env, waits))
}

// pendingNote says which attempts of env a release waits on, within eventNoteLimit: the
// attempts that fit, then how many more there are.
func pendingNote(env string, waits []string) string {
	const room = 32 // "and <n> more" after the last attempt that fits
	note := fmt.Sprintf("%d barrier attempt(s) of environment %s have no evidence of their end; nothing is written until they end: ",
		len(waits), env)
	for i, w := range waits {
		if len(note)+len(w)+len("; ")+room > eventNoteLimit {
			return note + fmt.Sprintf("and %d more", len(waits)-i)
		}
		note += w + "; "
	}
	return strings.TrimSuffix(note, "; ")
}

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
	namespaces, err := a.namespacesOf(ctx, release)
	if err != nil {
		return nil, err
	}
	if len(namespaces) == 0 {
		return nil, fmt.Errorf("status of release %s/%s: %w: the registration authorizes no namespace yet", release.Namespace, release.Name, ErrNotRegistered)
	}
	if err := a.open(ctx, Environment(release), namespaces); err != nil {
		return nil, err
	}
	w, err := a.endAttempts(ctx, release)
	if err != nil {
		return nil, err
	}
	if err := w.HoldAll(ctx, namespaces, a.Operator); err != nil {
		return nil, err
	}
	return w, nil
}

// namespacesOf returns, sorted, the namespaces the registration of release's environment
// authorizes, App and Run: the cell's one registration whose identity is the release's
// environment, which must authorize the release's namespace. None, when it authorizes none
// yet.
func (a *Applier) namespacesOf(ctx context.Context, release *loopruntimev1.EnvironmentRelease) ([]string, error) {
	var regs loopruntimev1.EnvironmentRegistrationList
	if err := a.Reader.List(ctx, &regs, client.InNamespace(a.Writes.Namespace)); err != nil {
		return nil, fmt.Errorf("list the cell's registrations: %w", err)
	}
	env := Environment(release)
	var found []loopruntimev1.EnvironmentRegistration
	for _, r := range regs.Items {
		if r.Spec.Identity.EnvironmentUID == env {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("%w: %s has %d registrations in %s", ErrNotRegistered, env, len(found), a.Writes.Namespace)
	}
	names := make([]string, 0, len(found[0].Spec.Namespaces))
	for _, n := range found[0].Spec.Namespaces {
		names = append(names, n.Name)
	}
	if len(names) == 0 {
		return nil, nil
	}
	if !slices.Contains(names, release.Namespace) {
		return nil, fmt.Errorf("%w: the registration of %s authorizes %v, not %s", ErrNotRegistered, env, names, release.Namespace)
	}
	slices.Sort(names)
	return names, nil
}

// open opens the environment's record with namespaces, and fences it at the applier's
// generation. A record already open with other namespaces is not widened
// (ErrRecordNamespaces): its namespaces are fixed when it opens.
func (a *Applier) open(ctx context.Context, env string, namespaces []string) error {
	if err := a.Writes.Open(ctx, env, a.Generation, namespaces...); err != nil {
		return err
	}
	rec, err := a.Writes.Get(ctx, env)
	if err != nil {
		return err
	}
	if got := slices.Sorted(slices.Values(rec.Namespaces)); !slices.Equal(got, namespaces) {
		return fmt.Errorf("%w: the record of %s holds %v, the registration authorizes %v", ErrRecordNamespaces, env, got, namespaces)
	}
	return a.fence(ctx, env)
}

// fence makes the applier's generation the current one of the environment's record, before
// the first write it sends there: a record at an older generation advances to it, and from
// then on the barrier refuses every attempt of the older ones. A record at a newer generation
// means a later leader took over, and this one writes nothing (barrier.ErrStaleGeneration).
// The attempts of an older generation still open after the advance end on their evidence
// before anything is written (ResolvePending and endAttempts), so no write of the old leader
// can be stored after the new leader's first one.
func (a *Applier) fence(ctx context.Context, env string) error {
	rec, err := a.Writes.Get(ctx, env)
	if err != nil {
		return err
	}
	switch {
	case rec.Generation == a.Generation:
		return nil
	case rec.Generation > a.Generation:
		return fmt.Errorf("%w: leader generation %d, and the record of %s is at %d: a later leader took over",
			barrier.ErrStaleGeneration, a.Generation, env, rec.Generation)
	}
	return a.Writes.Advance(ctx, env, a.Generation)
}

// endAttempts is the writer of release's environment once the attempts its record holds open
// end on their evidence: while one has none, ErrAttemptPending. It reads the record, and
// writes it only to end an attempt.
func (a *Applier) endAttempts(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (*barrier.Writer, error) {
	env := Environment(release)
	w := a.writer(env)
	open, err := a.openAttempts(ctx, release, env, w)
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

// sameSpec reads release again and returns it, or nil when the object is another one or its
// spec moved since release was read.
func (a *Applier) sameSpec(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (*loopruntimev1.EnvironmentRelease, error) {
	live := &loopruntimev1.EnvironmentRelease{}
	if err := a.Reader.Get(ctx, client.ObjectKeyFromObject(release), live); err != nil {
		return nil, fmt.Errorf("read release %s/%s again: %w", release.Namespace, release.Name, err)
	}
	if live.UID != release.UID || live.Generation != release.Generation {
		return nil, nil
	}
	return live, nil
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
