// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package apply writes the objects of one environment release into a cell with server side
// apply from controller-runtime, and keeps the writes recoverable: every effect is recorded
// in a journal before it starts and is closed only on evidence read from the API server.
//
// The rules it implements are the cell operator's (plan sections 6.2 and 6.4):
//   - declarative fields go through server side apply with a stable field manager and no
//     force; a conflict is returned, never overwritten;
//   - a field another controller owns after bootstrap (the Service selector Argo Rollouts
//     scopes with its template hash, the weighted list of a TraefikService) is written on
//     CREATE only and never declared again, because server side apply treats both as atomic;
//   - an unchanged object is not written;
//   - DELETE carries the UID and the resourceVersion that were read;
//   - absence is confirmed only when no recorded operation is still undetermined.
package apply

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Labels and annotations that give a child its structural identity.
const (
	// LabelOwnerUID holds the UID of the EnvironmentRelease that owns the child.
	LabelOwnerUID = "runtime.getloopscale.com/owner-uid"
	// LabelRevision holds the revision of the release that last wrote the child.
	LabelRevision = "runtime.getloopscale.com/revision"
	// AnnotationOperation holds the journal operation that created the child.
	AnnotationOperation = "runtime.getloopscale.com/operation"
)

// Field managers. Each set of fields has one stable manager.
const (
	// ManagerDeclarative applies the declarative fields of every child.
	ManagerDeclarative = "loopscale-operator"
	// ManagerCreate writes the initial object, including the fields other controllers own later.
	ManagerCreate = "loopscale-operator-create"
	// ManagerScaleHandoff holds spec.replicas while an autoscaler takes over.
	ManagerScaleHandoff = "loop-scale-handoff"
)

// Mode says how a child is written after it exists.
type Mode int

const (
	// ModeApply creates the child, then keeps its declarative fields applied.
	ModeApply Mode = iota
	// ModeCreateOnly creates the child and never writes it again (a Job).
	ModeCreateOnly
)

// Desired is one child as the release wants it.
type Desired struct {
	Object *unstructured.Unstructured
	// CreateOnly lists the field paths the CREATE writes and the declarative apply never
	// declares, because another controller owns them after bootstrap.
	CreateOnly [][]string
	Mode       Mode
}

// Owner identifies the release that writes the children.
type Owner struct {
	UID      string
	Revision int64
}

// ObjectRef names one object and, for a DELETE, the identity that was read.
type ObjectRef struct {
	GVK             schema.GroupVersionKind
	Namespace       string
	Name            string
	UID             types.UID
	ResourceVersion string
}

func (r ObjectRef) String() string {
	return fmt.Sprintf("%s %s/%s", r.GVK.Kind, r.Namespace, r.Name)
}

// Outcome reports what Apply did.
type Outcome int

const (
	Unchanged Outcome = iota
	Created
	Applied
)

func (o Outcome) String() string {
	switch o {
	case Created:
		return "created"
	case Applied:
		return "applied"
	default:
		return "unchanged"
	}
}

var (
	// ErrForeignObject is returned for an object of the same name another owner holds.
	ErrForeignObject = errors.New("object belongs to another owner")
	// ErrStaleRevision is returned when the cell already holds a newer revision.
	ErrStaleRevision = errors.New("cell holds a newer revision")
	// ErrIndeterminate is returned while a recorded operation has no evidence of its end.
	ErrIndeterminate = errors.New("an operation in flight has no evidence of its end")
	// ErrTerminating is returned for an object the API server is deleting: the write waits
	// for the next reconcile, after it is gone.
	ErrTerminating = errors.New("object is being deleted")
)

// ConflictError is a server side apply conflict with another field manager. It becomes a
// status condition; the applier never forces past it.
type ConflictError struct {
	Ref ObjectRef
	Err error
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("field conflict on %s: %v", e.Ref, e.Err)
}

func (e *ConflictError) Unwrap() error { return e.Err }

// PreconditionError is a DELETE or write refused because the object changed since it was read.
type PreconditionError struct {
	Ref ObjectRef
	Err error
}

func (e *PreconditionError) Error() string {
	return fmt.Sprintf("precondition failed on %s: %v", e.Ref, e.Err)
}

func (e *PreconditionError) Unwrap() error { return e.Err }

// Applier writes the children of one owner.
type Applier struct {
	// Writer sends the writes. Reads never go through its cache.
	Writer client.Client
	// Reader reads straight from the API server (the manager's APIReader).
	Reader client.Reader
	// Journal records each effect before it starts.
	Journal Journal
	// Audit, when set, gives the outcome of a request the API server finished.
	Audit AuditLog
	// NotReceivedAfter bounds how long after an operation is recorded its request can still
	// reach the API server: the client's request timeout plus the API server's own
	// (--request-timeout). Past it, an operation the audit log never saw had no effect. Zero
	// keeps such an operation open for good.
	NotReceivedAfter time.Duration
	Owner            Owner
}

// RefOf returns the reference of an object.
func RefOf(u *unstructured.Unstructured) ObjectRef {
	return ObjectRef{
		GVK:             u.GroupVersionKind(),
		Namespace:       u.GetNamespace(),
		Name:            u.GetName(),
		UID:             u.GetUID(),
		ResourceVersion: u.GetResourceVersion(),
	}
}

// Apply writes one child and returns what it did.
func (a *Applier) Apply(ctx context.Context, d Desired) (Outcome, error) {
	obj := a.stamp(d.Object)
	ref := RefOf(obj)

	live, err := a.get(ctx, ref)
	if err != nil {
		return Unchanged, err
	}
	created := false
	if live == nil {
		live, err = a.create(ctx, obj)
		if err != nil {
			return Unchanged, err
		}
		created = true
	}
	if err := a.checkIdentity(live); err != nil {
		return Unchanged, err
	}
	if live.GetDeletionTimestamp() != nil {
		// A write now would land on an object about to disappear. The next reconcile
		// creates it again once it is gone.
		return Unchanged, fmt.Errorf("%s: %w", ref, ErrTerminating)
	}
	if d.Mode == ModeCreateOnly {
		return outcome(created, false), nil
	}
	if live, err = a.releaseCreateFields(ctx, live, d.CreateOnly); err != nil {
		return Unchanged, err
	}

	cfg := declarative(obj, d.CreateOnly)
	cfg.SetResourceVersion(live.GetResourceVersion())
	needed, err := a.needsApply(ctx, cfg, live)
	if err != nil {
		return Unchanged, err
	}
	if !needed {
		return outcome(created, false), nil
	}
	if err := a.applyDeclarative(ctx, cfg, ref, false); err != nil {
		return Unchanged, err
	}
	return outcome(created, true), nil
}

func outcome(created, applied bool) Outcome {
	switch {
	case created:
		return Created
	case applied:
		return Applied
	default:
		return Unchanged
	}
}

// stamp copies the object and sets its structural identity.
func (a *Applier) stamp(in *unstructured.Unstructured) *unstructured.Unstructured {
	obj := in.DeepCopy()
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[LabelOwnerUID] = a.Owner.UID
	labels[LabelRevision] = strconv.FormatInt(a.Owner.Revision, 10)
	obj.SetLabels(labels)
	return obj
}

func (a *Applier) get(ctx context.Context, ref ObjectRef) (*unstructured.Unstructured, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(ref.GVK)
	err := a.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, live)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", ref, err)
	}
	return live, nil
}

// create writes the full object, the fields other controllers own later included.
func (a *Applier) create(ctx context.Context, obj *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	ref := RefOf(obj)
	op := a.newOperation(OpCreate, ref)
	if err := a.Journal.Begin(ctx, op); err != nil {
		return nil, err
	}
	toCreate := obj.DeepCopy()
	annotations := toCreate.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[AnnotationOperation] = op.ID
	toCreate.SetAnnotations(annotations)

	err := a.Writer.Create(WithAuditID(ctx, op.ID), toCreate, client.FieldOwner(ManagerCreate))
	if apierrors.IsAlreadyExists(err) {
		// Someone created it first. The identity check that follows decides whether it is ours.
		if err := a.Journal.Complete(ctx, op.ID); err != nil {
			return nil, err
		}
		live, err := a.get(ctx, ref)
		if err != nil {
			return nil, err
		}
		if live == nil {
			return nil, fmt.Errorf("create %s: already exists, then absent on read", ref)
		}
		return live, nil
	}
	if err != nil {
		// The operation stays in the journal: Resolve decides from the API server whether the
		// CREATE reached storage.
		return nil, fmt.Errorf("create %s: %w", ref, err)
	}
	if err := a.Journal.Complete(ctx, op.ID); err != nil {
		return nil, err
	}
	return toCreate, nil
}

func (a *Applier) checkIdentity(live *unstructured.Unstructured) error {
	ref := RefOf(live)
	labels := live.GetLabels()
	if labels[LabelOwnerUID] != a.Owner.UID {
		return fmt.Errorf("%s: %w (owner %q)", ref, ErrForeignObject, labels[LabelOwnerUID])
	}
	if rev, err := strconv.ParseInt(labels[LabelRevision], 10, 64); err == nil && rev > a.Owner.Revision {
		return fmt.Errorf("%s: %w (cell %d, writer %d)", ref, ErrStaleRevision, rev, a.Owner.Revision)
	}
	return nil
}

// needsApply reports whether the declarative fields differ from the live object, or the
// declarative manager does not hold them yet. It asks the API server for a dry run, so the
// comparison sees the same defaulting and admission the real write would.
func (a *Applier) needsApply(ctx context.Context, cfg, live *unstructured.Unstructured) (bool, error) {
	if !HoldsApply(live, ManagerDeclarative) {
		return true, nil
	}
	dry := cfg.DeepCopy()
	err := a.Writer.Apply(ctx, client.ApplyConfigurationFromUnstructured(dry),
		client.FieldOwner(ManagerDeclarative), client.DryRunAll)
	if err != nil {
		return false, a.writeError(RefOf(live), err)
	}
	return !sameContent(dry, live), nil
}

// applyDeclarative sends the declarative fields. force is set only for a transfer the type
// matrix authorizes; the resourceVersion in cfg makes the write conditional on what was read.
func (a *Applier) applyDeclarative(ctx context.Context, cfg *unstructured.Unstructured, ref ObjectRef, force bool) error {
	op := a.newOperation(OpApply, ref)
	if err := a.Journal.Begin(ctx, op); err != nil {
		return err
	}
	opts := []client.ApplyOption{client.FieldOwner(ManagerDeclarative)}
	if force {
		opts = append(opts, client.ForceOwnership)
	}
	if err := a.Writer.Apply(WithAuditID(ctx, op.ID), client.ApplyConfigurationFromUnstructured(cfg.DeepCopy()), opts...); err != nil {
		return a.writeError(ref, err)
	}
	return a.Journal.Complete(ctx, op.ID)
}

func (a *Applier) writeError(ref ObjectRef, err error) error {
	if apierrors.IsConflict(err) {
		if isFieldManagerConflict(err) {
			return &ConflictError{Ref: ref, Err: err}
		}
		return &PreconditionError{Ref: ref, Err: err}
	}
	return fmt.Errorf("write %s: %w", ref, err)
}

func isFieldManagerConflict(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	if details == nil {
		return false
	}
	for _, cause := range details.Causes {
		if cause.Type == metav1.CauseTypeFieldManagerConflict {
			return true
		}
	}
	return false
}

// Delete removes one object, on condition that it is still the UID and resourceVersion in ref.
func (a *Applier) Delete(ctx context.Context, ref ObjectRef) error {
	if ref.UID == "" || ref.ResourceVersion == "" {
		return fmt.Errorf("delete %s: UID and resourceVersion are required", ref)
	}
	op := a.newOperation(OpDelete, ref)
	if err := a.Journal.Begin(ctx, op); err != nil {
		return err
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(ref.GVK)
	obj.SetNamespace(ref.Namespace)
	obj.SetName(ref.Name)
	uid := ref.UID
	rv := ref.ResourceVersion
	err := a.Writer.Delete(WithAuditID(ctx, op.ID), obj,
		client.Preconditions{UID: &uid, ResourceVersion: &rv},
		client.PropagationPolicy(metav1.DeletePropagationForeground))
	switch {
	case apierrors.IsNotFound(err):
	case apierrors.IsConflict(err):
		// Nothing was deleted: the object changed or was replaced since it was read.
		if cerr := a.Journal.Complete(ctx, op.ID); cerr != nil {
			return cerr
		}
		return &PreconditionError{Ref: ref, Err: err}
	case err != nil:
		return fmt.Errorf("delete %s: %w", ref, err)
	}
	return a.Journal.Complete(ctx, op.ID)
}

// Prune deletes every object of the given kinds in namespace that carries this owner and is
// not in desired. Kinds are walked in reverse, so dependents go before what they depend on.
func (a *Applier) Prune(ctx context.Context, namespace string, kinds []schema.GroupVersionKind, desired []Desired) error {
	want := map[string]bool{}
	for _, d := range desired {
		want[key(d.Object.GroupVersionKind(), d.Object.GetName())] = true
	}
	for i := len(kinds) - 1; i >= 0; i-- {
		items, err := a.listOwned(ctx, namespace, kinds[i])
		if err != nil {
			return err
		}
		for _, item := range items {
			if want[key(kinds[i], item.GetName())] || item.GetDeletionTimestamp() != nil {
				continue
			}
			if err := a.Delete(ctx, RefOf(&item)); err != nil {
				return err
			}
		}
	}
	return nil
}

func key(gvk schema.GroupVersionKind, name string) string {
	return gvk.GroupKind().String() + "/" + name
}

// listOwned reads every object of kind in namespace that belongs to this owner, page by page,
// straight from the API server.
func (a *Applier) listOwned(ctx context.Context, namespace string, kind schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
	created, err := a.Journal.Created(ctx)
	if err != nil {
		return nil, err
	}
	var out []unstructured.Unstructured
	cont := ""
	for {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
		if err := a.Reader.List(ctx, list, client.InNamespace(namespace), client.Limit(250), client.Continue(cont)); err != nil {
			return nil, fmt.Errorf("list %s in %s: %w", kind.Kind, namespace, err)
		}
		for _, item := range list.Items {
			if a.owns(&item, created) {
				out = append(out, item)
			}
		}
		cont = list.GetContinue()
		if cont == "" {
			return out, nil
		}
	}
}

// ConfirmAbsence reports whether no object of this owner remains in namespace. It refuses to
// answer while a recorded operation has no evidence of its end: a CREATE the API server
// admitted may still reach storage after the list.
func (a *Applier) ConfirmAbsence(ctx context.Context, namespace string, kinds []schema.GroupVersionKind) (bool, error) {
	open, err := a.Resolve(ctx)
	if err != nil {
		return false, err
	}
	if len(open) > 0 {
		return false, fmt.Errorf("%w: %d open, first %s %s", ErrIndeterminate, len(open), open[0].Kind, open[0].Ref)
	}
	for _, kind := range kinds {
		items, err := a.listOwned(ctx, namespace, kind)
		if err != nil {
			return false, err
		}
		if len(items) > 0 {
			return false, nil
		}
	}
	return true, nil
}

// HoldsApply reports whether manager has an Apply entry in the object's managed fields.
func HoldsApply(obj *unstructured.Unstructured, manager string) bool {
	for _, mf := range obj.GetManagedFields() {
		if mf.Manager == manager && mf.Operation == metav1.ManagedFieldsOperationApply {
			return true
		}
	}
	return false
}

// declarative returns the apply configuration of obj: its identity and declarative fields,
// without the create-only paths and without what the server owns.
func declarative(obj *unstructured.Unstructured, createOnly [][]string) *unstructured.Unstructured {
	cfg := obj.DeepCopy()
	for _, path := range createOnly {
		unstructured.RemoveNestedField(cfg.Object, path...)
	}
	unstructured.RemoveNestedField(cfg.Object, "status")
	for _, f := range []string{"managedFields", "uid", "creationTimestamp", "generation", "resourceVersion"} {
		unstructured.RemoveNestedField(cfg.Object, "metadata", f)
	}
	return cfg
}

// sameContent compares two versions of an object, ignoring what changes on every write.
func sameContent(a, b *unstructured.Unstructured) bool {
	return reflect.DeepEqual(comparable(a), comparable(b))
}

func comparable(u *unstructured.Unstructured) map[string]any {
	c := u.DeepCopy().Object
	for _, f := range []string{"managedFields", "resourceVersion", "generation"} {
		unstructured.RemoveNestedField(c, "metadata", f)
	}
	return c
}

func newOperationID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("operation id: %v", err))
	}
	// An Audit-ID the API server accepts: a UUID.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (a *Applier) newOperation(kind OpKind, ref ObjectRef) Operation {
	return Operation{ID: newOperationID(), Kind: kind, Ref: ref, Revision: a.Owner.Revision, Started: time.Now()}
}

// owns reports whether obj was created by this owner. Labels and annotations alone are not
// enough: other controllers copy both to what they make (KEDA to the HPA of a ScaledObject).
// An object counts when it carries the owner label and the create manager's entry, or the
// annotation of a CREATE the journal recorded for this very object, so losing the label does
// not hide it either.
func (a *Applier) owns(obj *unstructured.Unstructured, created map[string]string) bool {
	if ref, ok := created[obj.GetAnnotations()[AnnotationOperation]]; ok && ref == RefOf(obj).String() {
		return true
	}
	if obj.GetLabels()[LabelOwnerUID] != a.Owner.UID {
		return false
	}
	for _, mf := range obj.GetManagedFields() {
		if mf.Manager == ManagerCreate {
			return true
		}
	}
	return false
}
