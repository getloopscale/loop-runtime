// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// Effects runs the effects of the revision a release's intent names: validation, apply,
// health. The reconciler calls it only with a release read from the API server whose
// finalizer and intent are both already persisted.
type Effects interface {
	Apply(ctx context.Context, release *loopruntimev1.EnvironmentRelease) (reconcile.Result, error)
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
var OperatorConditions = []string{loopruntimev1.TypeReady, loopruntimev1.TypeReconciling, loopruntimev1.TypeStalled}

// RecordStatus writes what the operator's status field manager owns on the release: every
// field of status but the conditions of other writers, which it leaves out of the apply so
// it never shares or takes their ownership. The write is a server-side apply conditional
// on the UID and resourceVersion of release. Every status write of the operator goes
// through it.
func RecordStatus(ctx context.Context, c client.Client, release *loopruntimev1.EnvironmentRelease, status loopruntimev1.EnvironmentReleaseStatus) error {
	status = *status.DeepCopy()
	status.Conditions = slices.DeleteFunc(status.Conditions, func(c metav1.Condition) bool {
		return !slices.Contains(OperatorConditions, c.Type)
	})
	st, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&status)
	if err != nil {
		return fmt.Errorf("status of release %s/%s: %w", release.Namespace, release.Name, err)
	}
	apply := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": loopruntimev1.GroupVersion.String(), "kind": "EnvironmentRelease",
		"metadata": identity(release), "status": st,
	}}
	if err := c.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(apply), client.FieldOwner(FieldManagerStatus)); err != nil {
		return fmt.Errorf("record the status of release %s/%s: %w", release.Namespace, release.Name, err)
	}
	return nil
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
	}
	return &r, nil
}

// SetupWithManager registers the reconciler for EnvironmentReleases.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("environment-release").
		For(&loopruntimev1.EnvironmentRelease{}).
		Complete(r)
}

// Reconcile takes one step on the release. Each write ends the step, and the watch event
// of that write starts the next one from a fresh read, so effects never start on a state
// that was not read back.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	release := &loopruntimev1.EnvironmentRelease{}
	if err := r.Reader.Get(ctx, req.NamespacedName, release); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("read release %s: %w", req.NamespacedName, err)
	}
	if release.DeletionTimestamp == nil && !slices.Contains(release.Finalizers, loopruntimev1.EnvironmentReleaseFinalizer) {
		if err := r.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(finalizerApply(release)),
			client.FieldOwner(FieldManagerFinalizer)); err != nil {
			return reconcile.Result{}, fmt.Errorf("add the finalizer of release %s: %w", req.NamespacedName, err)
		}
		return reconcile.Result{}, nil
	}
	d := Admit(release)
	if d.Persist && !equality.Semantic.DeepEqual(d.Status, release.Status) {
		if err := RecordStatus(ctx, r.Client, release, d.Status); err != nil {
			return reconcile.Result{}, err
		}
		return reconcile.Result{}, nil
	}
	if !d.Effects {
		return reconcile.Result{}, nil
	}
	return r.Effects.Apply(ctx, release)
}
