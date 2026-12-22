// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
)

var (
	// ErrWriterReplaced: an autoscaler being retired was replaced by another object of the
	// same name, which is a new writer, not the retired one.
	ErrWriterReplaced = errors.New("the retired writer was replaced by another object")
	// ErrWriterRemains: something still scales the workload.
	ErrWriterRemains = errors.New("another writer still scales the workload")
	// ErrWriterUnverified: a writer named to a handoff, or the autoscaler it applies, is not
	// an autoscaler of this owner targeting the workload under the identity recorded.
	ErrWriterUnverified = errors.New("scale handoff writer is not verified")
	// ErrWriterPending: an autoscaler CREATE in the workload's namespace has no known outcome,
	// so a writer of the workload may exist that no read shows yet.
	ErrWriterPending = errors.New("an autoscaler create is in flight")
	// ErrNotOwner: spec.replicas is not owned the way the transfer starts from.
	ErrNotOwner = errors.New("spec.replicas is not owned as the transfer requires")
)

var (
	gvkHPA          = schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"}
	gvkScaledObject = schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"}
)

const pathReplicas = "spec.replicas"

// ScaleHandoff moves spec.replicas of a workload between the operator and autoscalers without
// the count ever falling to the default of one replica and without two writers at once (plan
// section 6.2, B7). Every write is journaled and conditional on the resourceVersion read; a
// concurrent change restarts the step from a new read.
type ScaleHandoff struct {
	Applier *Applier
	// BeforeTakeover runs between the read of /scale and the write that holds its value.
	// Tests use it to change the count concurrently.
	BeforeTakeover func(ctx context.Context) error
	// Restarts counts the steps a concurrent change invalidated.
	Restarts int
	// Poll is the interval of the reads that wait for a retired writer to disappear.
	Poll time.Duration
	// GiveUpAfter ends that wait with an error. It never stands for evidence: the writer is
	// retired only when a read finds it gone.
	GiveUpAfter time.Duration
}

// ToAutoscaler hands spec.replicas from the declarative configuration to an autoscaler.
// workload is the desired workload under ScalingAutoscaled, without spec.replicas; autoscaler
// is the HPA or the ScaledObject that will own the count.
//
//  1. The workload is ours, the declarative manager owns spec.replicas and nothing scales it.
//  2. ManagerScaleHandoff applies the current count, sharing the field.
//  3. The autoscaler is applied.
//  4. The declarative configuration drops spec.replicas; the handoff manager keeps the value
//     until the autoscaler writes another one and takes it.
func (h *ScaleHandoff) ToAutoscaler(ctx context.Context, workload, autoscaler Desired) error {
	a := h.Applier
	// A CREATE an earlier process sent (the autoscaler, say) may have stored its object:
	// its identity is recorded before the transfer decides who the writers are.
	if _, err := a.Resolve(ctx); err != nil {
		return fmt.Errorf("scale handoff: %w", err)
	}
	if !slices.Contains(workload.Modalities, objectcontract.ScalingAutoscaled) {
		return fmt.Errorf("%w: the workload handed to an autoscaler is applied under %s", ErrContractViolation, objectcontract.ScalingAutoscaled)
	}
	if _, err := planFor(workload); err != nil {
		return err
	}
	ref := RefOf(workload.Object)
	if err := h.preflight(ctx, ref, nil, &autoscaler); err != nil {
		return err
	}
	for {
		live, err := a.ownedWorkload(ctx, ref)
		if err != nil {
			return err
		}
		// Only the autoscaler this transfer applies may already scale the workload: an
		// earlier process got that far before it stopped.
		if err := h.requireOnlyWriter(ctx, ref, &autoscaler); err != nil {
			return err
		}
		owners, err := ownersOf(live, pathReplicas)
		if err != nil {
			return err
		}
		if !slices.Contains(owners, ManagerDeclarative+"/Apply") {
			// The declarative configuration already dropped the count: an earlier process
			// finished the transfer up to its last apply. What owns the count now must hold it.
			if len(owners) == 0 {
				return fmt.Errorf("%w: %s on %s has no owner", ErrNotOwner, pathReplicas, ref)
			}
			break
		}
		replicas, found, err := unstructured.NestedInt64(live.Object, "spec", "replicas")
		if err != nil || !found {
			return fmt.Errorf("scale handoff: %s has no spec.replicas to hand over (found %v): %v", ref, found, err)
		}
		err = a.applyAs(ctx, replicasConfig(live, replicas), RefOf(live), ManagerScaleHandoff, false, nil)
		if h.restart(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("scale handoff: hold the count of %s: %w", ref, err)
		}
		held, err := a.get(ctx, ref)
		if err != nil {
			return err
		}
		if err := requireOwners(held, []string{ManagerDeclarative + "/Apply", ManagerScaleHandoff + "/Apply"}, nil); err != nil {
			return err
		}
		break
	}
	if err := h.applyStep(ctx, autoscaler); err != nil {
		return fmt.Errorf("scale handoff: autoscaler: %w", err)
	}
	if err := h.applyStep(ctx, workload); err != nil {
		return fmt.Errorf("scale handoff: workload without replicas: %w", err)
	}
	after, err := a.get(ctx, ref)
	if err != nil {
		return err
	}
	return requireHeld(after)
}

// requireHeld checks the count is held by someone other than the declarative configuration:
// the handoff manager, or the autoscaler, which takes it on its first write through /scale.
func requireHeld(live *unstructured.Unstructured) error {
	entries, err := ownerEntries(live, pathReplicas)
	if err != nil {
		return err
	}
	held := len(entries) > 0
	var owners []string
	for _, e := range entries {
		owners = append(owners, e.Manager+"/"+string(e.Operation)+"/"+e.Subresource)
		handoff := e.Manager == ManagerScaleHandoff && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == ""
		// The HPA controller (for an HPA, or the one KEDA makes) writes through /scale.
		scaler := e.Manager == ManagerHPAController && e.Operation == metav1.ManagedFieldsOperationUpdate && e.Subresource == "scale"
		if !handoff && !scaler {
			held = false
		}
	}
	if !held {
		return fmt.Errorf("%w: %s on %s is owned by %v, want only the handoff manager or the HPA controller through /scale", ErrNotOwner, pathReplicas, RefOf(live), owners)
	}
	return nil
}

// ManagerHPAController is the field manager of the HPA controller's writes through /scale.
const ManagerHPAController = "kube-controller-manager"

// preflight checks, before any write of a handoff, that no autoscaler CREATE is in flight
// in the namespace (but the one applying to), that every writer to retire is an autoscaler
// this owner recorded under its UID, targeting the workload and derived from nothing, and
// that the autoscaler to apply targets the workload.
func (h *ScaleHandoff) preflight(ctx context.Context, target ObjectRef, from []ObjectRef, to *Desired) error {
	a := h.Applier
	pending, err := a.Journal.Pending(ctx)
	if err != nil {
		return err
	}
	for _, op := range pending {
		gk := op.Ref.GVK.GroupKind()
		if op.Kind != OpCreate || op.Ref.Namespace != target.Namespace || (gk != gvkHPA.GroupKind() && gk != gvkScaledObject.GroupKind()) {
			continue
		}
		if to != nil && gk == to.Object.GroupVersionKind().GroupKind() && op.Ref.Name == to.Object.GetName() {
			continue
		}
		return fmt.Errorf("%w: %s of %s has no known outcome", ErrWriterPending, op.ID, op.Ref)
	}
	if to != nil {
		d := to.Object
		if !isAutoscaler(d.GroupVersionKind()) || d.GetNamespace() != target.Namespace {
			return fmt.Errorf("%w: the autoscaler to apply is %s %s/%s", ErrWriterUnverified, d.GetKind(), d.GetNamespace(), d.GetName())
		}
		if ok, err := targets(d, target); err != nil || !ok {
			return fmt.Errorf("%w: %s %s does not target %s (%v)", ErrWriterUnverified, d.GetKind(), d.GetName(), target, err)
		}
	}
	if len(from) == 0 {
		return nil
	}
	inv, err := a.Journal.Inventory(ctx)
	if err != nil {
		return err
	}
	for _, w := range from {
		if !isAutoscaler(w.GVK) || w.UID == "" || w.Namespace != target.Namespace {
			return fmt.Errorf("%w: %s (UID %q) is not an identified autoscaler of %s", ErrWriterUnverified, w, w.UID, target.Namespace)
		}
		rec, ok := inv[w.UID]
		if !ok || rec.OwnerUID != a.Owner.UID || rec.Group != w.GVK.Group || rec.Kind != w.GVK.Kind || rec.Namespace != w.Namespace || rec.Name != w.Name {
			return fmt.Errorf("%w: UID %s of %s is not recorded for this owner", ErrWriterUnverified, w.UID, w)
		}
		live, err := a.get(ctx, w)
		if err != nil {
			return err
		}
		if live == nil {
			continue // already gone
		}
		if live.GetUID() != w.UID {
			return fmt.Errorf("%w: %s is UID %s, the recorded writer was %s", ErrWriterReplaced, w, live.GetUID(), w.UID)
		}
		if ctrl := metav1.GetControllerOfNoCopy(live); ctrl != nil {
			return fmt.Errorf("%w: %s is derived from %s %s; retire its owner instead", ErrWriterUnverified, w, ctrl.Kind, ctrl.Name)
		}
		if ok, err := targets(live, target); err != nil || !ok {
			return fmt.Errorf("%w: %s does not target %s (%v)", ErrWriterUnverified, w, target, err)
		}
	}
	return nil
}

func isAutoscaler(gvk schema.GroupVersionKind) bool {
	return gvk.GroupKind() == gvkHPA.GroupKind() || gvk.GroupKind() == gvkScaledObject.GroupKind()
}

// targets reports whether an autoscaler's scaleTargetRef names the workload.
func targets(item *unstructured.Unstructured, target ObjectRef) (bool, error) {
	ref, _, _ := unstructured.NestedStringMap(item.Object, "spec", "scaleTargetRef")
	apiVersion, kindName := ref["apiVersion"], ref["kind"]
	if item.GroupVersionKind().GroupKind() == gvkScaledObject.GroupKind() {
		// KEDA's defaults (apis/keda/v1alpha1/scaledobject_types.go).
		if apiVersion == "" {
			apiVersion = "apps/v1"
		}
		if kindName == "" {
			kindName = "Deployment"
		}
	}
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return false, fmt.Errorf("scale handoff: %s %s targets apiVersion %q: %w", item.GetKind(), item.GetName(), apiVersion, err)
	}
	return gv.Group == target.GVK.Group && kindName == target.GVK.Kind && ref["name"] == target.Name, nil
}

// ToManual hands spec.replicas from autoscalers back to the declarative configuration.
// writers are the autoscalers to retire, owners before what they derive (the ScaledObject;
// the HPA KEDA made for it goes with it); workload is the desired workload under
// ScalingManual.
//
//  1. Each writer is deleted on its UID and resourceVersion; its absence is read back, and a
//     read of every autoscaler in the namespace finds none that scales the workload.
//  2. /scale is read, and ManagerScaleHandoff applies that current value, conditional on the
//     resourceVersion read.
//  3. The declarative manager applies the workload with the manual count. The dry run before
//     it admits a conflict on spec.replicas alone, and the apply forces only that.
//  4. ManagerScaleHandoff releases the field; the declarative manager alone owns it.
func (h *ScaleHandoff) ToManual(ctx context.Context, workload Desired, writers []ObjectRef) error {
	a := h.Applier
	// A CREATE an earlier process sent (the autoscaler, say) may have stored its object:
	// its identity is recorded before the transfer decides who the writers are.
	if _, err := a.Resolve(ctx); err != nil {
		return fmt.Errorf("scale handoff: %w", err)
	}
	if !slices.Contains(workload.Modalities, objectcontract.ScalingManual) {
		return fmt.Errorf("%w: the workload taken back is applied under %s", ErrContractViolation, objectcontract.ScalingManual)
	}
	if _, err := planFor(workload); err != nil {
		return err
	}
	ref := RefOf(workload.Object)
	if _, err := a.ownedWorkload(ctx, ref); err != nil {
		return err
	}
	if err := h.preflight(ctx, ref, writers, nil); err != nil {
		return err
	}
	for _, w := range writers {
		if err := h.retire(ctx, w); err != nil {
			return err
		}
	}
	if err := h.awaitNoWriters(ctx, ref, nil); err != nil {
		return err
	}
	if err := h.holdCurrent(ctx, ref); err != nil {
		return err
	}
	for {
		live, err := a.ownedWorkload(ctx, ref)
		if err != nil {
			return err
		}
		rec, err := a.authorize(ctx, live)
		if err != nil {
			return err
		}
		take := declarative(a.stamp(workload.Object), nil)
		take.SetUID(live.GetUID())
		take.SetResourceVersion(live.GetResourceVersion())
		err = a.onlyReplicasConflict(ctx, take, RefOf(live))
		if err == nil {
			rec.Revision = a.Owner.Revision
			err = a.applyAs(ctx, take, RefOf(live), ManagerDeclarative, true, &rec)
		}
		if h.restart(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("scale handoff: take over the count of %s: %w", ref, err)
		}
		break
	}
	if err := h.releaseHold(ctx, ref); err != nil {
		return err
	}
	after, err := a.get(ctx, ref)
	if err != nil {
		return err
	}
	return requireOwners(after, []string{ManagerDeclarative + "/Apply"}, []string{ManagerScaleHandoff + "/Apply"})
}

// SwitchAutoscaler replaces the autoscalers in from with to (an HPA with a ScaledObject, or
// back). The count is held by ManagerScaleHandoff at its current value, then every writer in
// from is retired and confirmed gone, and only then is to applied, so two autoscalers never
// scale the workload at once and the count never falls to a default.
func (h *ScaleHandoff) SwitchAutoscaler(ctx context.Context, workload Desired, from []ObjectRef, to Desired) error {
	a := h.Applier
	// A CREATE an earlier process sent (the autoscaler, say) may have stored its object:
	// its identity is recorded before the transfer decides who the writers are.
	if _, err := a.Resolve(ctx); err != nil {
		return fmt.Errorf("scale handoff: %w", err)
	}
	if !slices.Contains(workload.Modalities, objectcontract.ScalingAutoscaled) {
		return fmt.Errorf("%w: the workload is applied under %s", ErrContractViolation, objectcontract.ScalingAutoscaled)
	}
	if _, err := planFor(workload); err != nil {
		return err
	}
	ref := RefOf(workload.Object)
	live, err := a.ownedWorkload(ctx, ref)
	if err != nil {
		return err
	}
	if err := requireOwners(live, nil, []string{ManagerDeclarative + "/Apply"}); err != nil {
		return err
	}
	if err := h.preflight(ctx, ref, from, &to); err != nil {
		return err
	}
	if err := h.holdCurrent(ctx, ref); err != nil {
		return err
	}
	for _, w := range from {
		if err := h.retire(ctx, w); err != nil {
			return err
		}
	}
	if err := h.awaitNoWriters(ctx, ref, &to); err != nil {
		return err
	}
	if err := h.applyStep(ctx, to); err != nil {
		return fmt.Errorf("scale handoff: new autoscaler: %w", err)
	}
	if err := h.applyStep(ctx, workload); err != nil {
		return fmt.Errorf("scale handoff: workload: %w", err)
	}
	return nil
}

// stepAttempts bounds how many times one step of a handoff starts again because the object
// changed between its read and its write.
const stepAttempts = 20

// applyStep applies one desired object of a handoff that is already past its point of no
// return (the count is held, the old writers are gone). A controller that writes the object
// right after its CREATE (KEDA adds its finalizer) makes the next conditional write fail its
// precondition; the step starts again from a new read, as a new journaled operation. Any
// other error ends the handoff.
func (h *ScaleHandoff) applyStep(ctx context.Context, d Desired) error {
	var err error
	for attempt := 0; attempt < stepAttempts; attempt++ {
		if _, err = h.Applier.Apply(ctx, d); err == nil || !h.restart(err) {
			return err
		}
	}
	return fmt.Errorf("%s changed under %d attempts in a row: %w", RefOf(d.Object), stepAttempts, err)
}

// restart reports whether err is a precondition failure, counting it.
func (h *ScaleHandoff) restart(err error) bool {
	var pre *PreconditionError
	if errors.As(err, &pre) {
		h.Restarts++
		return true
	}
	return false
}

// holdCurrent reads /scale and applies its value as ManagerScaleHandoff, conditional on the
// resourceVersion of that read.
func (h *ScaleHandoff) holdCurrent(ctx context.Context, ref ObjectRef) error {
	a := h.Applier
	for {
		live, err := a.ownedWorkload(ctx, ref)
		if err != nil {
			return err
		}
		scale := &unstructured.Unstructured{}
		scale.SetGroupVersionKind(autoscalingv1.SchemeGroupVersion.WithKind("Scale"))
		if err := a.Writer.SubResource("scale").Get(ctx, live, scale); err != nil {
			return fmt.Errorf("scale handoff: read /scale of %s: %w", ref, err)
		}
		if scale.GetUID() != live.GetUID() {
			// The workload was replaced between the two reads: the count belongs to another object.
			h.Restarts++
			continue
		}
		current, found, err := unstructured.NestedInt64(scale.Object, "spec", "replicas")
		if err != nil || !found {
			return fmt.Errorf("scale handoff: /scale of %s has no spec.replicas (found %v): %v", ref, found, err)
		}
		if h.BeforeTakeover != nil {
			if err := h.BeforeTakeover(ctx); err != nil {
				return err
			}
		}
		read := RefOf(live)
		read.ResourceVersion = scale.GetResourceVersion()
		hold := replicasConfig(live, current)
		hold.SetResourceVersion(read.ResourceVersion)
		err = a.applyAs(ctx, hold, read, ManagerScaleHandoff, false, nil)
		if h.restart(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("scale handoff: hold the count of %s: %w", ref, err)
		}
		return nil
	}
}

// releaseHold applies an empty configuration as ManagerScaleHandoff, which gives up its
// ownership of spec.replicas.
func (h *ScaleHandoff) releaseHold(ctx context.Context, ref ObjectRef) error {
	a := h.Applier
	for {
		live, err := a.ownedWorkload(ctx, ref)
		if err != nil {
			return err
		}
		release := identityOnly(live)
		release.SetResourceVersion(live.GetResourceVersion())
		err = a.applyAs(ctx, release, RefOf(live), ManagerScaleHandoff, false, nil)
		if h.restart(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("scale handoff: release the hold on %s: %w", ref, err)
		}
		return nil
	}
}

// ownedWorkload reads the workload and checks it is this owner's.
func (a *Applier) ownedWorkload(ctx context.Context, ref ObjectRef) (*unstructured.Unstructured, error) {
	live, err := a.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	if live == nil {
		return nil, fmt.Errorf("scale handoff: %s does not exist", ref)
	}
	if _, err := a.authorize(ctx, live); err != nil {
		return nil, fmt.Errorf("scale handoff: %w", err)
	}
	return live, nil
}

// identityOnly is the identity of live, its UID and resourceVersion included, so an apply of
// it is conditional on that very object.
func identityOnly(live *unstructured.Unstructured) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(live.GroupVersionKind())
	u.SetNamespace(live.GetNamespace())
	u.SetName(live.GetName())
	u.SetUID(live.GetUID())
	u.SetResourceVersion(live.GetResourceVersion())
	return u
}

func replicasConfig(live *unstructured.Unstructured, replicas int64) *unstructured.Unstructured {
	u := identityOnly(live)
	u.SetResourceVersion(live.GetResourceVersion())
	u.Object["spec"] = map[string]any{"replicas": replicas}
	return u
}

// requireOwners checks the managers of spec.replicas: every one in want owns it and none in
// refuse does.
func requireOwners(live *unstructured.Unstructured, want, refuse []string) error {
	owners, err := ownersOf(live, pathReplicas)
	if err != nil {
		return err
	}
	for _, w := range want {
		if !slices.Contains(owners, w) {
			return fmt.Errorf("%w: %s on %s is owned by %v, want %s among them", ErrNotOwner, pathReplicas, RefOf(live), owners, w)
		}
	}
	for _, r := range refuse {
		if slices.Contains(owners, r) {
			return fmt.Errorf("%w: %s on %s is still owned by %s (%v)", ErrNotOwner, pathReplicas, RefOf(live), r, owners)
		}
	}
	return nil
}

// writersOf returns every autoscaler in the workload's namespace whose target is the workload.
func (a *Applier) writersOf(ctx context.Context, target ObjectRef) ([]unstructured.Unstructured, error) {
	var out []unstructured.Unstructured
	for _, kind := range []schema.GroupVersionKind{gvkHPA, gvkScaledObject} {
		items, err := a.listAll(ctx, target.Namespace, kind)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			item.SetGroupVersionKind(kind)
			ok, err := targets(&item, target)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, item)
			}
		}
	}
	return out, nil
}

// requireOnlyWriter fails when anything but the desired autoscaler (or what it derives)
// scales the workload.
func (h *ScaleHandoff) requireOnlyWriter(ctx context.Context, target ObjectRef, desired *Desired) error {
	writers, err := h.Applier.writersOf(ctx, target)
	if err != nil {
		return err
	}
	var names []string
	for i := range writers {
		ok, err := h.Applier.isDesiredWriter(ctx, &writers[i], desired)
		if err != nil {
			return err
		}
		if !ok {
			names = append(names, writers[i].GetKind()+"/"+writers[i].GetName())
		}
	}
	if len(names) > 0 {
		return fmt.Errorf("%w: %s is scaled by %s", ErrWriterRemains, target, strings.Join(names, ", "))
	}
	return nil
}

// isDesiredWriter reports whether w is the desired autoscaler, recorded for this owner
// under the same identity, or derived from it (the HPA KEDA makes for a ScaledObject, its
// controller reference matching the recorded UID).
func (a *Applier) isDesiredWriter(ctx context.Context, w *unstructured.Unstructured, desired *Desired) (bool, error) {
	if desired == nil {
		return false, nil
	}
	want := desired.Object
	same := func(u *unstructured.Unstructured) (bool, error) {
		if u.GroupVersionKind().GroupKind() != want.GroupVersionKind().GroupKind() || u.GetName() != want.GetName() || u.GetNamespace() != want.GetNamespace() {
			return false, nil
		}
		if _, err := a.authorize(ctx, u); err != nil {
			if errors.Is(err, ErrForeignObject) || errors.Is(err, ErrStaleRevision) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	if ok, err := same(w); ok || err != nil {
		return ok, err
	}
	ctrl := metav1.GetControllerOfNoCopy(w)
	if ctrl == nil {
		return false, nil
	}
	gv, err := schema.ParseGroupVersion(ctrl.APIVersion)
	if err != nil {
		return false, err
	}
	// The only derivation a handoff accepts: the HPA KEDA makes for a ScaledObject.
	if w.GroupVersionKind().GroupKind() != gvkHPA.GroupKind() || gv.WithKind(ctrl.Kind).GroupKind() != gvkScaledObject.GroupKind() {
		return false, nil
	}
	owner, err := a.get(ctx, ObjectRef{GVK: gv.WithKind(ctrl.Kind), Namespace: w.GetNamespace(), Name: ctrl.Name})
	if err != nil || owner == nil || owner.GetUID() != ctrl.UID {
		return false, err
	}
	return same(owner)
}

// awaitNoWriters reads every autoscaler of the namespace until none scales the workload. A
// writer that is not derived from another object, or whose controller still exists, ends the
// wait with ErrWriterRemains: only a derived writer whose owner is gone is waited for, because
// the garbage collector removes it.
func (h *ScaleHandoff) awaitNoWriters(ctx context.Context, target ObjectRef, desired *Desired) error {
	a := h.Applier
	return h.poll(ctx, "every writer of "+target.String()+" to be gone", func() (bool, error) {
		all, err := a.writersOf(ctx, target)
		if err != nil {
			return false, err
		}
		// The autoscaler the transfer applies, already there after an earlier process
		// stopped, is not a writer to retire.
		var writers []unstructured.Unstructured
		for i := range all {
			ok, err := a.isDesiredWriter(ctx, &all[i], desired)
			if err != nil {
				return false, err
			}
			if !ok {
				writers = append(writers, all[i])
			}
		}
		for i := range writers {
			w := &writers[i]
			ctrl := metav1.GetControllerOfNoCopy(w)
			if ctrl == nil {
				return false, fmt.Errorf("%w: %s %s", ErrWriterRemains, w.GetKind(), w.GetName())
			}
			gv, err := schema.ParseGroupVersion(ctrl.APIVersion)
			if err != nil {
				return false, err
			}
			owner, err := a.get(ctx, ObjectRef{GVK: gv.WithKind(ctrl.Kind), Namespace: w.GetNamespace(), Name: ctrl.Name})
			if err != nil {
				return false, err
			}
			if owner != nil && owner.GetUID() == ctrl.UID {
				return false, fmt.Errorf("%w: %s %s, derived from %s %s, which still exists", ErrWriterRemains, w.GetKind(), w.GetName(), ctrl.Kind, ctrl.Name)
			}
		}
		return len(writers) == 0, nil
	})
}

// retire deletes one writer, on the UID the caller recorded (when set) and the
// resourceVersion read now, and returns once a read finds it gone. A writer derived from
// another object is never deleted here; it goes with its owner.
func (h *ScaleHandoff) retire(ctx context.Context, w ObjectRef) error {
	a := h.Applier
	live, err := a.get(ctx, w)
	if err != nil {
		return err
	}
	if live == nil {
		return nil
	}
	if w.UID == "" {
		return fmt.Errorf("%w: retire %s without the UID recorded for it", ErrWriterUnverified, w)
	}
	if live.GetUID() != w.UID {
		return fmt.Errorf("%w: %s is UID %s, the recorded writer was %s", ErrWriterReplaced, w, live.GetUID(), w.UID)
	}
	if ctrl := metav1.GetControllerOfNoCopy(live); ctrl != nil {
		return fmt.Errorf("scale handoff: %s is derived from %s %s; retire its owner instead", w, ctrl.Kind, ctrl.Name)
	}
	if live.GetDeletionTimestamp() == nil {
		if _, err := a.authorize(ctx, live); err != nil {
			return fmt.Errorf("scale handoff: retire %s: %w", w, err)
		}
		if err := a.Delete(ctx, RefOf(live), metav1.DeletePropagationBackground); err != nil {
			return fmt.Errorf("scale handoff: retire %s: %w", w, err)
		}
	}
	return h.poll(ctx, w.String()+" to be gone", func() (bool, error) {
		now, err := a.get(ctx, w)
		if err != nil {
			return false, err
		}
		if now != nil && now.GetUID() != live.GetUID() {
			return false, fmt.Errorf("%w: %s came back as UID %s", ErrWriterReplaced, w, now.GetUID())
		}
		return now == nil, nil
	})
}

func (h *ScaleHandoff) poll(ctx context.Context, what string, done func() (bool, error)) error {
	interval, limit := h.Poll, h.GiveUpAfter
	if interval == 0 {
		interval = 200 * time.Millisecond
	}
	if limit == 0 {
		limit = 2 * time.Minute
	}
	deadline := time.Now().Add(limit)
	for {
		ok, err := done()
		if err != nil || ok {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("scale handoff: gave up after %s waiting for %s", limit, what)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// onlyReplicasConflict dry-runs cfg without force and accepts a field conflict only on
// spec.replicas, the one field the type matrix lets the operator take over here. Any other
// conflict is returned, so the forced write that follows can never take it silently.
func (a *Applier) onlyReplicasConflict(ctx context.Context, cfg *unstructured.Unstructured, ref ObjectRef) error {
	dry := cfg.DeepCopy()
	err := a.Writer.Apply(ctx, client.ApplyConfigurationFromUnstructured(dry),
		client.FieldOwner(ManagerDeclarative), client.DryRunAll)
	if err == nil {
		return nil
	}
	werr := a.writeError(ref, err)
	var conflict *ConflictError
	if !errors.As(werr, &conflict) {
		return werr
	}
	causes := conflictFields(err)
	if len(causes) == 0 {
		return werr
	}
	for _, field := range causes {
		if field != "."+pathReplicas {
			return werr
		}
	}
	return nil
}

func conflictFields(err error) []string {
	var status interface{ Status() metav1.Status }
	if !errors.As(err, &status) || status.Status().Details == nil {
		return nil
	}
	var out []string
	for _, cause := range status.Status().Details.Causes {
		if cause.Type == metav1.CauseTypeFieldManagerConflict {
			out = append(out, cause.Field)
		}
	}
	return out
}
