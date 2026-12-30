// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// Effects runs the effects of the revision a release's intent names: validation, apply,
// health. The reconciler calls it only with a release read from the API server whose
// finalizer and intent are both already persisted.
type Effects interface {
	Apply(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, error)
	// RecordStatus writes the status of release, decided on that read of it, as RecordStatus
	// builds it. In a cell it is a write of the barrier (Applier.RecordStatus): the status of a
	// release is fenced like every other write of the operator in an environment.
	RecordStatus(ctx context.Context, release *loopruntimev1.EnvironmentRelease, status loopruntimev1.EnvironmentReleaseStatus) error
	// RecoverStatus ends a status write that stopped before its fields went back to
	// FieldManagerStatus (barrier.HeldByAttempts on the status): the process died between
	// the write and its hand back, or the hand back did not finish. The next status write
	// would do it too, and a release may never take another.
	RecoverStatus(ctx context.Context, release *loopruntimev1.EnvironmentRelease) error
	// Settle confirms or gives up the environment's candidate on the outcome the delivery
	// agent recorded for it (status.candidateOutcome), before a new intent is admitted. It
	// says whether this step ends there: after it changed the record, or while the spec
	// names another revision than a candidate whose outcome is not recorded yet, since that
	// candidate holds the record until it is (ApplyDesign.tla Requery).
	Settle(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, bool, error)
}

// Field managers of the operator's writes to a release. Each one owns one set of fields, and
// every write is a server-side apply of that set alone: a write never sends a field its
// writer does not own, so an operator that does not know a field added later never drops
// it, and the release's spec is never part of a write.
const (
	FieldManagerFinalizer = "loop-cell-operator"
	FieldManagerStatus    = "loop-cell-operator-status"
)

// identity is the part of every apply that makes it conditional: the release's UID, which
// metadata keeps immutable, and the resourceVersion of the read the write was decided on.
func identity(release *loopruntimev1.EnvironmentRelease) map[string]any {
	return map[string]any{
		"name": release.Name, "namespace": release.Namespace,
		"uid": string(release.UID), "resourceVersion": release.ResourceVersion,
	}
}

func finalizerApply(release *loopruntimev1.EnvironmentRelease) *unstructured.Unstructured {
	meta := identity(release)
	meta["finalizers"] = []any{loopruntimev1.EnvironmentReleaseFinalizer}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": loopruntimev1.GroupVersion.String(), "kind": "EnvironmentRelease", "metadata": meta,
	}}
}

// OperatorConditions are the condition types the operator owns on a release. Every other
// condition belongs to another writer, and the operator never sends it.
var OperatorConditions = []string{loopruntimev1.TypeReady, loopruntimev1.TypeReconciling, loopruntimev1.TypeStalled, loopruntimev1.TypeRouteConverged, TypeRevisionFieldsOwned}

// ErrNewerStatusSchema is the refusal of a release whose status an operator with a newer
// status schema wrote: this operator would drop the fields it does not know (see
// loopruntimev1.EnvironmentReleaseStatusSchemaVersion).
var ErrNewerStatusSchema = errors.New("the status was written by an operator with a newer status schema")

// ErrUnreleasedStatusSchema is a status that holds a field newer than
// EnvironmentReleaseStatusWritableSchemaVersion: a field no published release of the
// operator knows yet, which the release one back would refuse to operate on.
var ErrUnreleasedStatusSchema = errors.New("the status holds a field that no published release of the operator knows")

// ReasonNewerStatusSchema is the reason of the Warning event the reconciler reports on a
// release it refuses with ErrNewerStatusSchema.
const ReasonNewerStatusSchema = "NewerStatusSchema"

// RecordStatus writes what the operator's status field manager owns on the release: every
// field of status but the conditions of other writers, which it leaves out of the apply so
// it never shares or takes their ownership, stamped with the lowest status schema version
// that knows every field it holds.
// The write is a server-side apply conditional on the UID and resourceVersion of release,
// so a status that a newer operator wrote after the read is refused too. It refuses, with
// ErrNewerStatusSchema and no write, a release read with a newer status schema, and, with
// ErrUnreleasedStatusSchema and no write, a status that sets a field newer than
// EnvironmentReleaseStatusWritableSchemaVersion that the release read does not hold.
// It sends the apply with c directly. In a cell, where the barrier fences the status, the
// operator writes the same apply through Applier.RecordStatus.
func RecordStatus(ctx context.Context, c client.Client, release *loopruntimev1.EnvironmentRelease, status loopruntimev1.EnvironmentReleaseStatus) error {
	return recordStatus(ctx, c, release, status, fieldSince, loopruntimev1.EnvironmentReleaseStatusWritableSchemaVersion)
}

// recordStatus is RecordStatus with the schema table and the writable schema as arguments.
func recordStatus(ctx context.Context, c client.Client, release *loopruntimev1.EnvironmentRelease, status loopruntimev1.EnvironmentReleaseStatus, since map[string]int64, writable int64) error {
	apply, err := statusApply(release, status, since, writable)
	if err != nil {
		return err
	}
	if err := c.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(apply), client.FieldOwner(FieldManagerStatus)); err != nil {
		return fmt.Errorf("record the status of release %s/%s: %w", release.Namespace, release.Name, err)
	}
	return nil
}

// statusApply is the apply of the status RecordStatus writes, or its refusal.
func statusApply(release *loopruntimev1.EnvironmentRelease, status loopruntimev1.EnvironmentReleaseStatus, since map[string]int64, writable int64) (*unstructured.Unstructured, error) {
	if err := checkStatusSchema(release); err != nil {
		return nil, fmt.Errorf("record the status: %w", err)
	}
	status = *status.DeepCopy()
	status.SchemaVersion = 0
	// The delivery agent's field: the operator reads it and never shares its ownership.
	status.CandidateOutcome = nil
	status.Conditions = slices.DeleteFunc(status.Conditions, func(c metav1.Condition) bool {
		return !slices.Contains(OperatorConditions, c.Type)
	})
	st, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&status)
	if err != nil {
		return nil, fmt.Errorf("status of release %s/%s: %w", release.Namespace, release.Name, err)
	}
	// confirmedRevision and candidateRevision restate the roots record, which keeps them:
	// they hold no state of their own. An operator that does not know them drops them with
	// its next write and loses nothing, and this one writes them again before any effect
	// (Applier.Settle). So they count toward no schema: counting them would make this
	// release wait for a published release that knows them before it could write them, and
	// would make the release before it refuse every status that holds them
	// (TestAnOperatorThatDoesNotKnowTheRestatedRevisionsKeepsOperating).
	projected := withoutProjections(st)
	required, err := requiredSchema(since, st)
	if err != nil {
		return nil, fmt.Errorf("status of release %s/%s: %w", release.Namespace, release.Name, err)
	}
	if required > writable {
		// A field newer than writable that the status read holds is one a newer operator
		// wrote, and this one knows it (checkStatusSchema): writing it back keeps operating
		// after a rollback. A field the status read does not hold is one this build writes.
		// The operator's conditions and another writer's have types of their own, so a
		// condition of another writer holds no field of the operator's.
		read, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&release.Status)
		if err != nil {
			return nil, fmt.Errorf("status of release %s/%s: %w", release.Namespace, release.Name, err)
		}
		if path, schema := unwrittenField(since, st, read, writable); path != "" {
			return nil, fmt.Errorf("status of release %s/%s sets %s, a field of status schema %d, and this operator writes up to schema %d: %w",
				release.Namespace, release.Name, path, schema, writable, ErrUnreleasedStatusSchema)
		}
	}
	st["schemaVersion"] = required
	maps.Copy(st, projected)
	apply := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": loopruntimev1.GroupVersion.String(), "kind": "EnvironmentRelease",
		"metadata": identity(release), "status": st,
	}}
	return apply, nil
}

// Reconciler drives one EnvironmentRelease through the first step of §6.2: finalizer and
// intent on record, then the effects.
type Reconciler struct {
	// Client writes the finalizer and the status, each by a server-side apply that carries
	// the UID and resourceVersion of the read, so a write over a release that changed since
	// is refused.
	Client client.Client
	// Reader reads releases from the API server, never from a cache: a decision to start
	// effects must rest on what is persisted.
	Reader  client.Reader
	Effects Effects
	// Events reports on a release what the operator refuses to do with it.
	Events events.EventRecorder
}

// New checks a Reconciler's dependencies.
func New(r Reconciler) (*Reconciler, error) {
	switch {
	case r.Client == nil:
		return nil, errors.New("releaseapply: Client is required")
	case r.Reader == nil:
		return nil, errors.New("releaseapply: Reader is required: it reads from the API server")
	case r.Effects == nil:
		return nil, errors.New("releaseapply: Effects is required")
	case r.Events == nil:
		return nil, errors.New("releaseapply: Events is required: a refused release is reported on it")
	}
	return &r, nil
}

// SetupWithManager registers the reconciler for EnvironmentReleases, queued by the updates
// ReleaseChanged lets through.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return r.setupWithManager(mgr, controller.Options{})
}

func (r *Reconciler) setupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("environment-release").
		For(&loopruntimev1.EnvironmentRelease{}, builder.WithPredicates(ReleaseChanged())).
		WithOptions(opts).
		Complete(r)
}

// ReleaseChanged drops the updates of a release that change only its status: the operator's
// own status writes, and another writer's conditions. Without it each status write queues the
// release again, and a pass that writes its status every time never stops. An update passes
// when the spec (the generation), the labels, the annotations or the finalizers changed, or
// when the release was marked for deletion or replaced by another object of its name (another
// UID, which an informer may deliver as one update). Finalizers move no generation, and the
// mark of deletion is checked on its own rather than through the generation the API server
// raises with it. So does an update that changes status.candidateOutcome, which the delivery
// agent writes and the operator acts on. A step that needs the next one after its own status
// write requeues instead (nextStep).
func ReleaseChanged() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.LabelChangedPredicate{},
		predicate.AnnotationChangedPredicate{},
		predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
			UpdateFunc: func(e event.UpdateEvent) bool {
				if e.ObjectOld == nil || e.ObjectNew == nil {
					return true
				}
				if e.ObjectOld.GetUID() != e.ObjectNew.GetUID() {
					return true
				}
				if e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero() {
					return true
				}
				if !slices.Equal(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers()) {
					return true
				}
				return candidateOutcomeChanged(e.ObjectOld, e.ObjectNew)
			},
		},
	)
}

// candidateOutcomeChanged reports whether the delivery agent recorded another outcome of a
// candidate between the two reads: the one status update the operator acts on, since it
// confirms or gives up the candidate.
func candidateOutcomeChanged(older, newer client.Object) bool {
	o, ok1 := older.(*loopruntimev1.EnvironmentRelease)
	n, ok2 := newer.(*loopruntimev1.EnvironmentRelease)
	if !ok1 || !ok2 {
		return true
	}
	a, b := o.Status.CandidateOutcome, n.Status.CandidateOutcome
	return (a == nil) != (b == nil) || (a != nil && *a != *b)
}

// nextStep is the requeue of a step whose own status write the watch no longer delivers: the
// next step runs at once, from a fresh read of the API server.
const nextStep = time.Millisecond

// Reconcile takes one step on the release. Each write ends the step, and the next one starts
// from a fresh read, so effects never start on a state that was not read back: the watch
// event of the finalizer starts it, and a status write requeues the release (nextStep),
// since ReleaseChanged drops the update it causes.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	release := &loopruntimev1.EnvironmentRelease{}
	if err := r.Reader.Get(ctx, req.NamespacedName, release); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("read release %s: %w", req.NamespacedName, err)
	}
	// A newer operator wrote the status: no write and no effect, so nothing it recorded is
	// lost and nothing runs on an intent this operator may not understand. The refusal is an
	// event on the release and a metric to alert on; the fix is to roll forward.
	if err := checkStatusSchema(release); err != nil {
		newerStatusSchemaRefusals.Inc()
		r.Events.Eventf(release, nil, corev1.EventTypeWarning, ReasonNewerStatusSchema, "Reconcile",
			"status schema %d is newer than this operator's %d: no status write and no effect until an operator that knows schema %d runs",
			release.Status.SchemaVersion, loopruntimev1.EnvironmentReleaseStatusSchemaVersion, release.Status.SchemaVersion)
		return reconcile.Result{}, err
	}
	if release.DeletionTimestamp == nil && !slices.Contains(release.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) {
		if err := r.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(finalizerApply(release)),
			client.FieldOwner(FieldManagerFinalizer)); err != nil {
			return reconcile.Result{}, fmt.Errorf("add the finalizer of release %s: %w", req.NamespacedName, err)
		}
		return reconcile.Result{}, nil
	}
	if barrier.HeldByAttempts(release, "status") {
		if err := r.Effects.RecoverStatus(ctx, release); err != nil {
			return reconcile.Result{}, err
		}
		// The hand back moved the release and the watch drops that update.
		return reconcile.Result{RequeueAfter: nextStep}, nil
	}
	// Settle runs on a release being deleted too: it confirms and gives up nothing there, and
	// restates the record before the Deleting status.
	if res, done, err := r.Effects.Settle(ctx, release); err != nil || done {
		return res, err
	}
	d := Admit(release)
	if d.Persist && !equality.Semantic.DeepEqual(d.Status, release.Status) {
		if err := r.Effects.RecordStatus(ctx, release, d.Status); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{RequeueAfter: nextStep}, nil
	}
	if !d.Effects {
		return reconcile.Result{}, nil
	}
	return r.Effects.Apply(ctx, release)
}
