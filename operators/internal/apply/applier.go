// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package apply writes the objects of one environment release into a cell with server side
// apply from controller-runtime, and keeps the writes recoverable: every effect is recorded
// in a journal before its request is built, sends exactly one request, and is closed only on
// evidence read from the API server.
//
// The rules it implements are the cell operator's (plan sections 4.3, 6.2 and 6.4), with the
// type matrix of operators/api/objectcontract deciding what each object may receive:
//   - declarative fields go through server side apply with the cell operator's field manager
//     and no force; a conflict is returned, never overwritten;
//   - a field the matrix gives to another controller after bootstrap (the Service selector
//     Argo Rollouts scopes with its template hash under a canary, the weighted list of a
//     TraefikService) is written on CREATE only and never declared again;
//   - an object of a kind the operator never writes (ApplyNone) is refused before any write;
//   - an unchanged object is not written, and neither is one whose owned fields are already
//     the operator's;
//   - every write but CREATE is conditional on the resourceVersion that was read, and DELETE
//     also on the UID;
//   - an object is pruned only when the journal holds its confirmed identity (UID) for this
//     owner and no newer revision wrote it;
//   - absence is confirmed only after the generation is closed, every operation has evidence
//     of its end and a full read of the namespace finds nothing of the owner.
package apply

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
	"github.com/getloopscale/loop-runtime/operators/internal/createuid"
)

// Labels and annotations that give a child its structural identity.
const (
	// LabelOwnerUID holds the UID of the EnvironmentRelease that owns the child.
	LabelOwnerUID = "runtime.getloopscale.com/owner-uid"
	// LabelRevision holds the revision of the release that last wrote the child.
	LabelRevision = "runtime.getloopscale.com/revision"
	// AnnotationOperation holds the journal operation that created the child.
	AnnotationOperation = createuid.OperationAnnotation
)

// Field managers, from the type matrix.
const (
	// ManagerDeclarative applies the declarative fields of every child.
	ManagerDeclarative = objectcontract.ManagerCellOperator
	// ManagerCreate writes the initial object, including the fields other controllers own later.
	ManagerCreate = objectcontract.ManagerCellOperatorCreate
	// ManagerScaleHandoff holds spec.replicas while it passes between owners.
	ManagerScaleHandoff = objectcontract.ManagerScaleHandoff
)

// Mode says how a child is written after it exists.
type Mode int

const (
	// ModeApply creates the child, then keeps its declarative fields applied.
	ModeApply Mode = iota
	// ModeCreateOnly creates the child and never writes it again (a Job).
	ModeCreateOnly
)

// Desired is one child as the release wants it, with the modalities that decide who owns
// its fields (objectcontract.Modality: a scaling one for a workload, a delivery one for a
// Service).
type Desired struct {
	Object     *unstructured.Unstructured
	Modalities []objectcontract.Modality
}

// Owner identifies the release that writes the children.
type Owner struct {
	UID      string
	Revision int64
}

// ObjectRef names one object and, for a conditional write, the identity that was read.
type ObjectRef struct {
	GVK             schema.GroupVersionKind `json:"gvk"`
	Namespace       string                  `json:"namespace"`
	Name            string                  `json:"name"`
	UID             types.UID               `json:"uid,omitempty"`
	ResourceVersion string                  `json:"resourceVersion,omitempty"`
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
	// ErrForeignObject is returned for an object this owner cannot prove it created.
	ErrForeignObject = errors.New("object belongs to another owner")
	// ErrStaleRevision is returned when the cell already holds a newer revision.
	ErrStaleRevision = errors.New("cell holds a newer revision")
	// ErrIndeterminate is returned while a recorded operation has no evidence of its end.
	ErrIndeterminate = errors.New("an operation in flight has no evidence of its end")
	// ErrTerminating is returned for an object the API server is deleting: the write waits
	// for the next reconcile, after it is gone.
	ErrTerminating = errors.New("object is being deleted")
	// ErrNotWritable: the type matrix says the operator never writes this object.
	ErrNotWritable = errors.New("the type matrix does not let the cell operator write this object")
	// ErrContractViolation: the desired object breaks the type matrix (a field it must not
	// declare, a modality missing or doubled).
	ErrContractViolation = errors.New("the desired object breaks the type matrix")
	// ErrNotClosing: absence is confirmed only for a closing generation.
	ErrNotClosing = errors.New("absence is confirmed only after the generation is closed")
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

// PreconditionError is a write or DELETE refused because the object changed since it was read.
type PreconditionError struct {
	Ref ObjectRef
	Err error
}

func (e *PreconditionError) Error() string {
	return fmt.Sprintf("precondition failed on %s: %v", e.Ref, e.Err)
}

func (e *PreconditionError) Unwrap() error { return e.Err }

// Applier writes the children of one owner, in one generation of the environment.
type Applier struct {
	// Writer sends the writes. Reads never go through its cache. Its rest.Config must pass
	// through SendAuditIDs.
	Writer client.Client
	// Reader reads straight from the API server (the manager's APIReader).
	Reader client.Reader
	// Journal records each effect before it starts, outside the environment's namespaces.
	Journal *ConfigMapJournal
	// Audit gives the audit events of an operation. Without it, an operation the object does
	// not prove ended stays open.
	Audit AuditLog
	// Identity is the username the API server authenticates the operator's requests as. An
	// audit event binds a CREATE to an object only when it is this user's request.
	Identity   string
	Owner      Owner
	Generation int64
}

// RefOf returns the reference of an object, with the UID and resourceVersion read.
func RefOf(u *unstructured.Unstructured) ObjectRef {
	return ObjectRef{
		GVK:             u.GroupVersionKind(),
		Namespace:       u.GetNamespace(),
		Name:            u.GetName(),
		UID:             u.GetUID(),
		ResourceVersion: u.GetResourceVersion(),
	}
}

// writePlan is what the type matrix allows for one desired object.
type writePlan struct {
	kind       objectcontract.KindInfo
	contract   objectcontract.ObjectContract
	createOnly [][]string
	mode       Mode
}

// planFor checks a desired object against the type matrix before anything is written.
func planFor(d Desired) (writePlan, error) {
	gvk := d.Object.GroupVersionKind()
	ref := RefOf(d.Object)
	info, ok := objectcontract.KindFor(gvk.GroupKind())
	if !ok {
		return writePlan{}, fmt.Errorf("%w: %s is not a kind of the matrix", ErrContractViolation, ref)
	}
	if !slices.Contains(info.ServedVersions, gvk.Version) {
		return writePlan{}, fmt.Errorf("%w: %s at %s, the matrix serves %v", ErrContractViolation, ref, gvk.Version, info.ServedVersions)
	}
	c, ok := objectcontract.ContractFor(gvk.GroupKind(), objectcontract.ProducerRenderer)
	if !ok || c.Apply == objectcontract.ApplyNone {
		return writePlan{}, fmt.Errorf("%w: %s", ErrNotWritable, ref)
	}
	p := writePlan{kind: info, contract: c}
	if c.Apply == objectcontract.ApplyCreateOnly {
		p.mode = ModeCreateOnly
	}

	// A field whose owner depends on the modality needs exactly one of its modalities.
	byPath := map[string][]objectcontract.Modality{}
	for _, f := range c.Fields {
		if f.When != objectcontract.ModalityAlways {
			byPath[f.Path] = append(byPath[f.Path], f.When)
		}
	}
	for path, whens := range byPath {
		n := 0
		for _, w := range whens {
			if slices.Contains(d.Modalities, w) {
				n++
			}
		}
		if n != 1 {
			return writePlan{}, fmt.Errorf("%w: who owns %s of %s depends on the modality; declare exactly one of %v (got %v)",
				ErrContractViolation, path, ref, whens, d.Modalities)
		}
	}
	for _, f := range c.Fields {
		if f.When != objectcontract.ModalityAlways && !slices.Contains(d.Modalities, f.When) {
			continue
		}
		path := strings.Split(f.Path, ".")
		_, present, err := unstructured.NestedFieldNoCopy(d.Object.Object, path...)
		if err != nil {
			return writePlan{}, fmt.Errorf("%w: %s of %s: %v", ErrContractViolation, f.Path, ref, err)
		}
		switch f.Write {
		case objectcontract.WriteEveryApply:
			if !present {
				return writePlan{}, fmt.Errorf("%w: %s must declare %s under %s", ErrContractViolation, ref, f.Path, f.When)
			}
		case objectcontract.WriteOnCreate:
			if !present {
				return writePlan{}, fmt.Errorf("%w: %s must carry %s for its CREATE under %s", ErrContractViolation, ref, f.Path, f.When)
			}
			p.createOnly = append(p.createOnly, path)
		case objectcontract.WriteNever, objectcontract.WriteHandoff:
			if present {
				return writePlan{}, fmt.Errorf("%w: %s must not declare %s under %s; %s owns it", ErrContractViolation, ref, f.Path, f.When, f.Manager)
			}
		}
	}
	return p, nil
}

// Apply writes one child and returns what it did.
func (a *Applier) Apply(ctx context.Context, d Desired) (Outcome, error) {
	p, err := planFor(d)
	if err != nil {
		return Unchanged, err
	}
	obj := a.stamp(d.Object)
	ref := RefOf(obj)

	live, err := a.get(ctx, ref)
	if err != nil {
		return Unchanged, err
	}
	created := false
	if live == nil {
		if live, err = a.create(ctx, obj, p); err != nil {
			return Unchanged, err
		}
		created = true
	}
	rec, err := a.authorize(ctx, live)
	if err != nil {
		return Unchanged, err
	}
	// The Secret cert-manager will issue for a Certificate has no owner reference: the link
	// is recorded now, before anything could clean it up.
	if live.GroupVersionKind().GroupKind() == gkCertificate {
		if name, _, _ := unstructured.NestedString(obj.Object, "spec", "secretName"); name != "" {
			if err := a.Journal.ExpectIssuance(ctx, issuanceOf(live, name)); err != nil {
				return Unchanged, err
			}
		}
	}
	if live.GetDeletionTimestamp() != nil {
		// A write now would land on an object about to disappear. The next reconcile
		// creates it again once it is gone.
		return Unchanged, fmt.Errorf("%s: %w", ref, ErrTerminating)
	}
	if p.mode == ModeCreateOnly {
		return outcome(created, false), nil
	}
	if live, err = a.releaseCreateFields(ctx, live, p.createOnly); err != nil {
		return Unchanged, err
	}

	cfg := declarative(obj, p.createOnly)
	cfg.SetUID(live.GetUID())
	cfg.SetResourceVersion(live.GetResourceVersion())
	needed, err := a.needsApply(ctx, cfg, live)
	if err != nil {
		return Unchanged, err
	}
	if !needed {
		return outcome(created, false), nil
	}
	rec.Revision = a.Owner.Revision
	if err := a.applyAs(ctx, cfg, RefOf(live), ManagerDeclarative, false, &rec); err != nil {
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

// record returns the confirmed identity of an object this owner created.
func (a *Applier) record(live *unstructured.Unstructured, opID string) Record {
	gvk := live.GroupVersionKind()
	info, _ := objectcontract.KindFor(gvk.GroupKind())
	rev, err := strconv.ParseInt(live.GetLabels()[LabelRevision], 10, 64)
	if err != nil {
		rev = a.Owner.Revision
	}
	return Record{
		Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, Resource: info.Resource,
		Namespace: live.GetNamespace(), Name: live.GetName(), UID: live.GetUID(),
		OwnerUID: a.Owner.UID, Revision: rev, Operation: opID,
	}
}

// create writes the full object, the fields other controllers own later included.
func (a *Applier) create(ctx context.Context, obj *unstructured.Unstructured, p writePlan) (*unstructured.Unstructured, error) {
	ref := RefOf(obj)
	op, err := a.begin(ctx, OpCreate, ref, "")
	if err != nil {
		return nil, err
	}
	toCreate := obj.DeepCopy()
	annotations := toCreate.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[AnnotationOperation] = op.ID
	toCreate.SetAnnotations(annotations)

	err = a.Writer.Create(WithAuditID(ctx, op.ID), toCreate, client.FieldOwner(ManagerCreate))
	if apierrors.IsAlreadyExists(err) {
		// A definite refusal: nothing was stored. Whoever holds the name, the ownership check
		// that follows decides whether it is ours.
		if err := a.Journal.Complete(ctx, op.ID, nil); err != nil {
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
		return nil, a.finish(ctx, op, fmt.Errorf("create %s: %w", ref, err), nil)
	}
	rec := a.record(toCreate, op.ID)
	return toCreate, a.finish(ctx, op, nil, &rec)
}

// begin records an operation of this generation before its request is built.
func (a *Applier) begin(ctx context.Context, kind OpKind, ref ObjectRef, subresource string) (Operation, error) {
	info, ok := objectcontract.KindFor(ref.GVK.GroupKind())
	if !ok {
		return Operation{}, fmt.Errorf("%w: %s is not a kind of the matrix", ErrContractViolation, ref)
	}
	if kind != OpCreate && ref.ResourceVersion == "" {
		return Operation{}, fmt.Errorf("a %s of %s must be conditional on the resourceVersion read", kind, ref)
	}
	op := Operation{
		ID: newOperationID(), Kind: kind, Ref: ref, Resource: info.Resource, Subresource: subresource,
		Revision: a.Owner.Revision, Generation: a.Generation, Started: time.Now(),
	}
	if err := a.Journal.Begin(ctx, op); err != nil {
		return Operation{}, err
	}
	return op, nil
}

// finish closes an operation whose request got a definite answer: success, or a refusal the
// API server sent (4xx). Anything else (a timeout, a 5xx, a lost connection, a transport
// error) leaves it in the journal for Resolve.
func (a *Applier) finish(ctx context.Context, op Operation, err error, rec *Record) error {
	if err == nil || definite(err) {
		if cerr := a.Journal.Complete(ctx, op.ID, recordIf(err == nil, rec)); cerr != nil {
			// The write's own answer is kept as text only: a caller that restarts on a
			// refused precondition must not restart on a journal that failed.
			if err != nil {
				return fmt.Errorf("record the end of operation %s: %w (the write answered: %v)", op.ID, cerr, err)
			}
			return fmt.Errorf("record the end of operation %s: %w", op.ID, cerr)
		}
	}
	return err
}

func recordIf(ok bool, rec *Record) *Record {
	if ok {
		return rec
	}
	return nil
}

func definite(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= 400 && code < 500
}

// authorize checks that live is an object this owner created: the journal holds its confirmed
// identity for this owner, its owner label is ours, and no newer revision wrote it.
func (a *Applier) authorize(ctx context.Context, live *unstructured.Unstructured) (Record, error) {
	inv, err := a.Journal.Inventory(ctx)
	if err != nil {
		return Record{}, err
	}
	return a.authorizeWith(inv, live)
}

func (a *Applier) authorizeWith(inv map[types.UID]Record, live *unstructured.Unstructured) (Record, error) {
	ref := RefOf(live)
	rec, ok := inv[live.GetUID()]
	if !ok || rec.OwnerUID != a.Owner.UID {
		return Record{}, fmt.Errorf("%s (UID %s): %w: no confirmed identity of this owner", ref, live.GetUID(), ErrForeignObject)
	}
	gvk := live.GroupVersionKind()
	if rec.Group != gvk.Group || rec.Kind != gvk.Kind || rec.Namespace != live.GetNamespace() || rec.Name != live.GetName() {
		return Record{}, fmt.Errorf("%s: %w: the recorded identity is %s %s/%s", ref, ErrForeignObject, rec.Kind, rec.Namespace, rec.Name)
	}
	labels := live.GetLabels()
	if labels[LabelOwnerUID] != a.Owner.UID {
		return Record{}, fmt.Errorf("%s: %w (owner label %q)", ref, ErrForeignObject, labels[LabelOwnerUID])
	}
	if rev, err := strconv.ParseInt(labels[LabelRevision], 10, 64); err == nil && rev > a.Owner.Revision {
		return Record{}, fmt.Errorf("%s: %w (cell %d, writer %d)", ref, ErrStaleRevision, rev, a.Owner.Revision)
	}
	if rec.Revision > a.Owner.Revision {
		return Record{}, fmt.Errorf("%s: %w (journal %d, writer %d)", ref, ErrStaleRevision, rec.Revision, a.Owner.Revision)
	}
	return rec, nil
}

// needsApply reports whether the declarative fields differ from the live object, or the
// declarative manager does not own exactly the fields it would own after the apply. It asks
// the API server for a dry run, so the comparison sees the same defaulting, admission and
// ownership the real write would.
func (a *Applier) needsApply(ctx context.Context, cfg, live *unstructured.Unstructured) (bool, error) {
	if err := conditionalApply(cfg, RefOf(live)); err != nil {
		return false, err
	}
	dry := cfg.DeepCopy()
	err := a.Writer.Apply(ctx, client.ApplyConfigurationFromUnstructured(dry),
		client.FieldOwner(ManagerDeclarative), client.DryRunAll)
	if err != nil {
		return false, a.writeError(RefOf(live), err)
	}
	same, err := sameOwnedFields(dry, live, ManagerDeclarative)
	if err != nil {
		return false, err
	}
	return !same || !sameContent(dry, live), nil
}

// applyAs sends an apply configuration as manager, journaled and conditional on the UID and
// resourceVersion in ref. force is set only for a transfer the type matrix authorizes. rec,
// when set, is recorded once the apply is confirmed.
//
// An apply is also a create: sent to a name that no longer exists, it stores a new object.
// Only the UID in the configuration makes the API server refuse it then (the resourceVersion
// is compared on the update path alone), so a request delayed past the object's deletion
// can never bring it back, and its end can be read from the object being gone.
func (a *Applier) applyAs(ctx context.Context, cfg *unstructured.Unstructured, ref ObjectRef, manager string, force bool, rec *Record) error {
	if err := conditionalApply(cfg, ref); err != nil {
		return err
	}
	op, err := a.begin(ctx, OpApply, ref, "")
	if err != nil {
		return err
	}
	opts := []client.ApplyOption{client.FieldOwner(manager)}
	if force {
		opts = append(opts, client.ForceOwnership)
	}
	err = a.Writer.Apply(WithAuditID(ctx, op.ID), client.ApplyConfigurationFromUnstructured(cfg.DeepCopy()), opts...)
	if err != nil {
		err = a.writeError(ref, err)
	}
	return a.finish(ctx, op, err, rec)
}

// conditionalApply checks that an apply configuration names the object it was read from: its
// UID and resourceVersion, both required.
func conditionalApply(cfg *unstructured.Unstructured, ref ObjectRef) error {
	if ref.UID == "" || ref.ResourceVersion == "" {
		return fmt.Errorf("apply %s: the UID and resourceVersion read are required", ref)
	}
	if cfg.GetUID() != ref.UID || cfg.GetResourceVersion() != ref.ResourceVersion {
		return fmt.Errorf("apply %s: configuration carries UID %q and resourceVersion %q, the read was %q and %q",
			ref, cfg.GetUID(), cfg.GetResourceVersion(), ref.UID, ref.ResourceVersion)
	}
	return nil
}

// patchAs sends a merge patch as manager, journaled; the patch must carry the resourceVersion
// in ref.
func (a *Applier) patchAs(ctx context.Context, obj *unstructured.Unstructured, ref ObjectRef, patch []byte, manager string) error {
	op, err := a.begin(ctx, OpPatch, ref, "")
	if err != nil {
		return err
	}
	err = a.Writer.Patch(WithAuditID(ctx, op.ID), obj, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(manager))
	if err != nil {
		err = a.writeError(ref, err)
	}
	return a.finish(ctx, op, err, nil)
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

// Delete removes one object, on condition that it is still the UID and resourceVersion in
// ref, with the given propagation.
func (a *Applier) Delete(ctx context.Context, ref ObjectRef, propagation metav1.DeletionPropagation) error {
	if ref.UID == "" || ref.ResourceVersion == "" {
		return fmt.Errorf("delete %s: UID and resourceVersion are required", ref)
	}
	op, err := a.begin(ctx, OpDelete, ref, "")
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(ref.GVK)
	obj.SetNamespace(ref.Namespace)
	obj.SetName(ref.Name)
	uid := ref.UID
	rv := ref.ResourceVersion
	err = a.Writer.Delete(WithAuditID(ctx, op.ID), obj,
		client.Preconditions{UID: &uid, ResourceVersion: &rv}, client.PropagationPolicy(propagation))
	switch {
	case err == nil, apierrors.IsNotFound(err):
		return a.finish(ctx, op, nil, nil)
	case apierrors.IsConflict(err):
		// Nothing was deleted: the object changed or was replaced since it was read.
		return a.finish(ctx, op, &PreconditionError{Ref: ref, Err: err}, nil)
	default:
		return a.finish(ctx, op, fmt.Errorf("delete %s: %w", ref, err), nil)
	}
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
