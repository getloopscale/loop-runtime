// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// ErrApplyConflict is an apply that could not be stored on the object it read: the object
// moved after the read, it was created meanwhile, or another manager owns a field the apply
// sets. Nothing of the apply is stored. The caller reads again and decides again; Apply never
// retries on its own.
var ErrApplyConflict = errors.New("barrier: the apply conflicts with the object as it now is")

// ErrFieldOwned is an ErrApplyConflict because another manager owns a field the apply sets:
// unlike a moved object, a new read does not end it.
var ErrFieldOwned = errors.New("barrier: another manager owns a field the apply sets")

// conflictOf is the ErrApplyConflict of a 409 answer, ErrFieldOwned with it when the answer
// names a field another manager owns.
func conflictOf(err error) error {
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Details != nil {
		for _, c := range status.Status().Details.Causes {
			if c.Type == metav1.CauseTypeFieldManagerConflict {
				return fmt.Errorf("%w: %w", ErrApplyConflict, ErrFieldOwned)
			}
		}
	}
	return ErrApplyConflict
}

// ErrAttemptPending is an apply refused because an attempt the record still holds open
// left its entry on the object: until the attempt ends, its write may still be stored, and
// the fields it holds are not the stable manager's to release.
var ErrAttemptPending = errors.New("barrier: an open attempt holds fields of the object")

// ErrHandBackIncomplete is entries of resolved attempts left on the object because it moved
// under every hand back. Whatever the apply stored stays stored; the next HandBack, which
// every Apply runs first, returns the entries.
var ErrHandBackIncomplete = errors.New("barrier: entries of resolved attempts are still on the object")

// ErrMixedVersions is entries to merge into one manager's entry recorded under different API
// versions: their field sets cannot be joined without a conversion.
var ErrMixedVersions = errors.New("barrier: the entries to merge have different API versions")

// handBackRounds bounds the reads a hand back makes when the object keeps moving under it.
// Each round reads again before it writes; past the bound the entries stay for the next
// recovery, which runs before every apply.
const handBackRounds = 3

// Apply writes obj by server-side apply through the barrier, so that the stable manager
// holds the operator's fields at rest and releases, at the next apply, what a revision omits
// (FieldOwnership.tla, ApplyDesign.tla "handoff"). The barrier admits a write only under the
// manager of its attempt, so an existing object takes three requests, each an attempt of its
// own and conditional on the resourceVersion it follows:
//  1. an update of managedFields alone that renames the stable entry to the apply's attempt;
//  2. the apply under the attempt's manager;
//  3. once the barrier resolved the attempt, the rename of its entry back to the stable
//     manager (HandBack).
//
// An absent object is created under the attempt's manager, then takes step 3. Before step 1,
// HandBack returns to the stable manager the entries every resolved attempt left behind, and
// a dry run of the apply under the stable manager decides whether there is anything to
// write: an apply that would store nothing sends no attempt, because a lost answer to it
// would leave no evidence (the object would not move). An entry of an attempt still open
// on the object is ErrAttemptPending. A conflict at step 1 or 2 is ErrApplyConflict, after
// the entry the attempt holds went back. A hand back that does not finish after a stored
// apply is ErrHandBackIncomplete. It returns the ID of the attempt that carried the apply,
// or "" when nothing was sent.
//
// With Status, the apply goes to the object's status subresource, under the same three
// requests: the renames are updates of the object's managedFields, and the apply and its
// dry run go to the status. The object must exist.
func (w *Writer) Apply(ctx context.Context, obj *unstructured.Unstructured, stable string, opts ...ApplyOption) (string, error) {
	o := optionsOf(opts)
	// The hand back checks the UID Follows names on its own read: an object that replaced
	// the one the write was decided on takes no write of it.
	if err := w.HandBack(ctx, obj, stable, opts...); err != nil {
		return "", err
	}
	live, found, err := w.read(ctx, obj)
	if err != nil {
		return "", err
	}
	if o.follows != nil {
		// After the hand back: an object gone, or one the hand back moved, makes the caller
		// read again.
		if err := o.follows.check(obj, live, found); err != nil {
			return "", err
		}
	}
	if !found && o.subresource != "" {
		return "", fmt.Errorf("apply of the %s of %s: the object does not exist", o.subresource, obj.GetName())
	}
	if found && o.expect != nil {
		// On the read every write of the apply is conditional on: an object that changed
		// after the check refuses the rename or the apply.
		if err := o.expect(live); err != nil {
			return "", fmt.Errorf("apply of %s: %w", obj.GetName(), err)
		}
	}
	if found {
		// The record is read after the object: an entry on the object was stored by an
		// attempt admitted before the read, so one the record no longer holds is resolved.
		r, err := w.Record.Get(ctx, w.Environment)
		if err != nil {
			return "", err
		}
		// A DELETE of this object is decided on record and may land at any time: keeping it,
		// even by an apply that stores nothing, would leave the revision on an object about
		// to go (#1710).
		if _, condemned := r.Condemned[live.GetUID()]; condemned {
			return "", fmt.Errorf("%w: %s %s/%s, UID %s", ErrCondemned, live.GetKind(), live.GetNamespace(), live.GetName(), live.GetUID())
		}
		for _, e := range live.GetManagedFields() {
			if _, aid, perr := parseFieldManager(e.Manager); perr == nil {
				if _, open := r.Pending[aid]; open {
					return "", fmt.Errorf("%w: attempt %s holds fields of %s", ErrAttemptPending, aid, obj.GetName())
				}
				if e.Subresource != o.subresource {
					// Another subresource's entry: the hand back of its writer returns it.
					continue
				}
				// Left by an attempt resolved after the hand back read the record.
				return "", fmt.Errorf("%w: attempt %s left its entry on %s after the hand back", ErrHandBackIncomplete, aid, obj.GetName())
			}
		}
		changed, err := w.changes(ctx, obj, live, stable, o.subresource)
		if err != nil || !changed {
			return "", err
		}
	}
	if !found {
		id, err := w.Create(ctx, obj.DeepCopy())
		if apierrors.IsAlreadyExists(err) {
			return id, fmt.Errorf("%w: %s was created after the read: %w", ErrApplyConflict, obj.GetName(), err)
		}
		if err != nil {
			return id, err
		}
		return id, w.HandBack(ctx, obj, stable, opts...)
	}
	id, err := NewAttemptID()
	if err != nil {
		return "", err
	}
	manager := FieldManager(w.Generation, id)
	// Step 1 only when the stable manager holds something to hand over: a rename that moves
	// nothing would store an identical object, and a lost answer to it would leave no
	// evidence. Without it, the apply is conditional on the version read.
	after := live.GetResourceVersion()
	stableEntry := func(e metav1.ManagedFieldsEntry) bool { return isStable(e, stable, o.subresource) }
	if slices.ContainsFunc(live.GetManagedFields(), stableEntry) {
		entries, err := renamed(live.GetManagedFields(), stableEntry, manager, o.subresource)
		if err != nil {
			return "", err
		}
		rename := live.DeepCopy()
		rename.SetManagedFields(entries)
		if _, err := w.Update(ctx, rename); err != nil {
			if apierrors.IsConflict(err) {
				return "", fmt.Errorf("%w: rename of %s's stable entry: %w", ErrApplyConflict, obj.GetName(), err)
			}
			return "", fmt.Errorf("rename of %s's stable entry to attempt %s: %w", obj.GetName(), id, err)
		}
		after = rename.GetResourceVersion()
	}
	apply := obj.DeepCopy()
	apply.SetUID(live.GetUID())
	apply.SetResourceVersion(after)
	apply.SetManagedFields(nil)
	var aerr error
	if o.subresource != "" {
		aerr = w.Client.SubResource(o.subresource).Apply(WithAuditID(ctx, id), client.ApplyConfigurationFromUnstructured(apply), client.FieldOwner(manager))
	} else {
		aerr = w.Client.Apply(WithAuditID(ctx, id), client.ApplyConfigurationFromUnstructured(apply), client.FieldOwner(manager))
	}
	var serr error
	if ev, ok := FromAnswer(id, aerr); ok {
		if rerr := w.Record.Resolve(ctx, w.Environment, ev); rerr != nil {
			serr = &resolveError{attempt: id, err: rerr, evidence: ev}
		}
	}
	// Step 3 follows the apply, stored or refused: the attempt's entry goes back either way.
	// An answer lost leaves the attempt open and its entry where it is, for recovery.
	herr := w.HandBack(ctx, obj, stable, opts...)
	return id, errors.Join(applyError(obj, aerr), serr, herr)
}

// ApplyOption changes what Apply does.
type ApplyOption func(*applyOptions)

type applyOptions struct {
	expect      func(live *unstructured.Unstructured) error
	subresource string
	follows     *followed
	attempt     string
}

// followed is the state of an object a write was decided on.
type followed struct {
	uid     types.UID
	version string
}

// check refuses, with ErrApplyConflict, an object that is not the state f names: gone, of
// another UID, or at another resourceVersion.
func (f *followed) check(obj, live *unstructured.Unstructured, found bool) error {
	if !found {
		return fmt.Errorf("%w: %s is gone, the apply follows %s at %s", ErrApplyConflict, obj.GetName(), f.uid, f.version)
	}
	if live.GetUID() != f.uid {
		return fmt.Errorf("%w: %s is UID %s, the apply follows UID %s", ErrApplyConflict, obj.GetName(), live.GetUID(), f.uid)
	}
	if live.GetResourceVersion() != f.version {
		return fmt.Errorf("%w: %s is at resourceVersion %s, the apply follows %s", ErrApplyConflict, obj.GetName(), live.GetResourceVersion(), f.version)
	}
	return nil
}

// HeldByAttempts reports whether an entry of obj's managedFields for subresource (empty for
// the object itself) is held by an attempt of the barrier: a write whose hand back has not
// run, or did not finish.
func HeldByAttempts(obj metav1.Object, subresource string) bool {
	for _, e := range obj.GetManagedFields() {
		if _, _, err := parseFieldManager(e.Manager); err == nil && e.Subresource == subresource {
			return true
		}
	}
	return false
}

// Status sends the apply, its dry run and the hand back of its entry to the status
// subresource of the object, which must exist.
func Status() ApplyOption {
	return func(o *applyOptions) { o.subresource = statusSubresource }
}

// Follows makes Apply refuse, with ErrApplyConflict and before its write, an object
// that is gone, or not at uid and resourceVersion version, when it reads it: the write was
// decided on that state. HandBack, and the hand back Apply starts with, check only the UID,
// on each read their update is conditional on: an object of another UID took the name after
// the caller's read and takes no write, and the update moves the resourceVersion by design.
// Apply checks the whole state after its first hand back: one that moved the object makes the
// apply refuse too, and the caller reads again.
func Follows(uid types.UID, version string) ApplyOption {
	return func(o *applyOptions) { o.follows = &followed{uid: uid, version: version} }
}

// OnlyAttempt makes HandBack return the entry of attempt id alone, and leave every other
// entry for the hand back of its own writer: a write that is not an apply of the stable
// manager (a certifying write) hands its fields to a manager of its own, which no apply
// releases.
func OnlyAttempt(id string) ApplyOption {
	return func(o *applyOptions) { o.attempt = id }
}

func optionsOf(opts []ApplyOption) applyOptions {
	var o applyOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// Expect makes Apply and HandBack refuse an existing object check refuses, with check's error
// and before they send anything. check sees the object as each read found it, and every write
// that follows a read (the hand back, the rename, the apply) is conditional on it, so the
// object a write lands on is the one check accepted. An object created after the read makes
// the create conflict (ErrApplyConflict), and the next Apply checks it.
func Expect(check func(live *unstructured.Unstructured) error) ApplyOption {
	return func(o *applyOptions) { o.expect = check }
}

// changes reports whether applying obj under the stable manager would store anything on the
// object as live is, by a dry run conditional on live's resourceVersion. A dry run passes the
// barrier without an attempt: it stores nothing.
func (w *Writer) changes(ctx context.Context, obj, live *unstructured.Unstructured, stable, subresource string) (bool, error) {
	dry := obj.DeepCopy()
	dry.SetUID(live.GetUID())
	dry.SetResourceVersion(live.GetResourceVersion())
	dry.SetManagedFields(nil)
	var err error
	if subresource != "" {
		err = w.Client.SubResource(subresource).Apply(ctx, client.ApplyConfigurationFromUnstructured(dry), client.FieldOwner(stable), client.DryRunAll)
	} else {
		err = w.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(dry), client.FieldOwner(stable), client.DryRunAll)
	}
	if apierrors.IsConflict(err) {
		return false, fmt.Errorf("%w: dry run of %s: %v", conflictOf(err), obj.GetName(), err)
	}
	if err != nil {
		return false, fmt.Errorf("dry run of %s: %w", obj.GetName(), err)
	}
	return !sameStored(live, dry), nil
}

// sameStored reports whether two states of an object hold the same: the same content and the
// same field sets per manager, whatever their resourceVersions and the times of the entries.
func sameStored(a, b *unstructured.Unstructured) bool {
	strip := func(u *unstructured.Unstructured) map[string]any {
		c := u.DeepCopy()
		unstructured.RemoveNestedField(c.Object, "metadata", "resourceVersion")
		entries := c.GetManagedFields()
		for i := range entries {
			entries[i].Time = nil
		}
		c.SetManagedFields(entries)
		return c.Object
	}
	return equality.Semantic.DeepEqual(strip(a), strip(b))
}

func applyError(obj client.Object, err error) error {
	if apierrors.IsConflict(err) {
		return fmt.Errorf("%w: apply of %s: %v", conflictOf(err), obj.GetName(), err)
	}
	if err != nil {
		return fmt.Errorf("apply of %s: %w", obj.GetName(), err)
	}
	return nil
}

// HandBack returns to the stable manager every entry of obj an attempt of the barrier holds
// whose attempt the record no longer holds open, by an update of managedFields conditional on
// the resourceVersion it read. It is step 3 of Apply, and the recovery of a process that
// stopped between steps. An entry of an attempt still open is left: its write may still be
// stored.
func (w *Writer) HandBack(ctx context.Context, obj client.Object, stable string, opts ...ApplyOption) error {
	o := optionsOf(opts)
	for range handBackRounds {
		live, found, err := w.read(ctx, obj)
		if err != nil || !found {
			return err
		}
		// On the read the hand back's update is conditional on: an object that took the name
		// after the caller's read is not the one the write was decided on.
		if o.follows != nil && live.GetUID() != o.follows.uid {
			return fmt.Errorf("hand back of %s: %w: %s is UID %s, the write follows UID %s", obj.GetName(), ErrApplyConflict, obj.GetName(), live.GetUID(), o.follows.uid)
		}
		r, err := w.Record.Get(ctx, w.Environment)
		if err != nil {
			return err
		}
		resolved := func(e metav1.ManagedFieldsEntry) bool {
			_, id, err := parseFieldManager(e.Manager)
			if err != nil || e.Subresource != o.subresource || (o.attempt != "" && id != o.attempt) {
				return false
			}
			_, open := r.Pending[id]
			return !open
		}
		held := false
		for _, e := range live.GetManagedFields() {
			if resolved(e) {
				held = true
			}
		}
		if !held {
			return nil
		}
		// On the read the hand back's update is conditional on.
		if o.expect != nil {
			if err := o.expect(live); err != nil {
				return fmt.Errorf("hand back of %s: %w", obj.GetName(), err)
			}
		}
		entries, err := renamed(live.GetManagedFields(), resolved, stable, o.subresource)
		if err != nil {
			return err
		}
		back := live.DeepCopy()
		back.SetManagedFields(entries)
		_, err = w.Update(ctx, back)
		// A conflict whose resolution failed leaves the hand back's attempt open: another hand
		// back while it is open would end the apply with an attempt pending and no error.
		var rerr *resolveError
		if apierrors.IsConflict(err) && !errors.As(err, &rerr) {
			continue
		}
		if err != nil {
			return fmt.Errorf("hand back the entries of %s: %w", obj.GetName(), err)
		}
		return nil
	}
	return fmt.Errorf("%w: %s moved under each of %d hand backs", ErrHandBackIncomplete, obj.GetName(), handBackRounds)
}

// read gets obj's current state from the API server.
func (w *Writer) read(ctx context.Context, obj client.Object) (*unstructured.Unstructured, bool, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	err := w.Client.Get(ctx, client.ObjectKeyFromObject(obj), live)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	return live, true, nil
}

func isStable(e metav1.ManagedFieldsEntry, stable, subresource string) bool {
	return e.Manager == stable && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == subresource
}

// renamed moves the fields of every entry match selects, and of the Apply entry manager
// already holds, into one Apply entry of manager, all of subresource (empty for the object
// itself). The API server keeps one Apply entry per manager and subresource, whatever its API
// version, and a second one sent replaces the first: the target's own fields must be in the
// one sent. Entries of different API versions are ErrMixedVersions.
func renamed(entries []metav1.ManagedFieldsEntry, match func(metav1.ManagedFieldsEntry) bool, manager, subresource string) ([]metav1.ManagedFieldsEntry, error) {
	var out []metav1.ManagedFieldsEntry
	var merged *fieldpath.Set
	version := ""
	for _, e := range entries {
		target := e.Manager == manager && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == subresource
		if !match(e) && !target {
			out = append(out, e)
			continue
		}
		if e.Subresource != subresource {
			return nil, fmt.Errorf("barrier: entry %s of subresource %q cannot move to %s of %q", e.Manager, e.Subresource, manager, subresource)
		}
		if merged != nil && e.APIVersion != version {
			return nil, fmt.Errorf("%w: %s under %s and %s", ErrMixedVersions, manager, version, e.APIVersion)
		}
		set := &fieldpath.Set{}
		if e.FieldsV1 != nil {
			if err := set.FromJSON(bytes.NewReader(e.FieldsV1.Raw)); err != nil {
				return nil, fmt.Errorf("barrier: fields of entry %s: %w", e.Manager, err)
			}
		}
		if merged == nil {
			merged, version = set, e.APIVersion
			continue
		}
		merged = merged.Union(set)
	}
	if merged == nil {
		return out, nil
	}
	raw, err := merged.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("barrier: fields of %s: %w", manager, err)
	}
	return append(out, metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationApply,
		Subresource: subresource, APIVersion: version, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: raw}, Time: ptr(metav1.Now())}), nil
}

func ptr[T any](v T) *T { return &v }
