// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
)

// Residue is an object of the owner that is still in the namespace, and why it stays.
type Residue struct {
	Ref    ObjectRef
	Reason string
}

func (r Residue) String() string { return fmt.Sprintf("%s (UID %s): %s", r.Ref, r.Ref.UID, r.Reason) }

// IdentityOf returns the REST identity of a desired object, the same at every API version.
func IdentityOf(u *unstructured.Unstructured) objectcontract.ObjectIdentity {
	gvk := u.GroupVersionKind()
	info, _ := objectcontract.KindFor(gvk.GroupKind())
	return objectcontract.ObjectIdentity{Group: gvk.Group, Resource: info.Resource, Kind: gvk.Kind, Namespace: u.GetNamespace(), Name: u.GetName()}
}

// Prune deletes the objects of the given kinds in namespace that this owner created and no
// longer wants. Discovery and authorization are separate steps:
//   - discovery reads every object of each kind, with no label selector, page by page, and
//     keeps the ones with any mark of this owner (owner label, a recorded UID, the annotation
//     of a recorded CREATE), so an object that lost its labels is still seen;
//   - authorization deletes only an object whose UID the journal confirmed for this owner,
//     under the same REST identity, written by no newer revision, without a controller owner
//     reference (a derived object goes with its owner), whose contract lets the operator
//     delete it, and that is in neither desired nor protected (the inventories of the other
//     revisions still in use).
//
// Kinds are walked in reverse, so dependents go before what they depend on. Every object
// discovered and not deleted is returned with the reason.
func (a *Applier) Prune(ctx context.Context, namespace string, kinds []schema.GroupVersionKind,
	desired []Desired, protected []objectcontract.ObjectIdentity) ([]Residue, error) {
	keep := map[objectcontract.ObjectIdentity]bool{}
	for _, d := range desired {
		keep[IdentityOf(d.Object)] = true
	}
	for _, id := range protected {
		keep[id] = true
	}
	inv, err := a.Journal.Inventory(ctx)
	if err != nil {
		return nil, err
	}
	creates, err := a.Journal.Creates(ctx)
	if err != nil {
		return nil, err
	}
	var residues []Residue
	for i := len(kinds) - 1; i >= 0; i-- {
		items, err := a.listAll(ctx, namespace, kinds[i])
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if !a.marked(&item, inv, creates) || keep[IdentityOf(&item)] {
				continue
			}
			propagation, reason := a.authorizeDelete(inv, &item)
			if reason != "" {
				residues = append(residues, Residue{Ref: RefOf(&item), Reason: reason})
				continue
			}
			if err := a.Delete(ctx, RefOf(&item), propagation); err != nil {
				return residues, err
			}
		}
	}
	return residues, nil
}

// marked reports whether obj carries any mark of this owner. A mark is never authority: it
// only brings the object to authorizeDelete, or keeps absence unconfirmed.
func (a *Applier) marked(obj *unstructured.Unstructured, inv map[types.UID]Record, creates map[string]Operation) bool {
	if rec, ok := inv[obj.GetUID()]; ok && rec.OwnerUID == a.Owner.UID {
		return true
	}
	if obj.GetLabels()[LabelOwnerUID] == a.Owner.UID {
		return true
	}
	_, ok := creates[obj.GetAnnotations()[AnnotationOperation]]
	return ok
}

// authorizeDelete returns the propagation to delete obj with, or why it must not be deleted.
func (a *Applier) authorizeDelete(inv map[types.UID]Record, obj *unstructured.Unstructured) (metav1.DeletionPropagation, string) {
	if obj.GetDeletionTimestamp() != nil {
		return "", "already being deleted"
	}
	if ctrl := metav1.GetControllerOfNoCopy(obj); ctrl != nil {
		return "", fmt.Sprintf("derived: its controller %s %s deletes it", ctrl.Kind, ctrl.Name)
	}
	if _, err := a.authorizeWith(inv, obj); err != nil {
		return "", err.Error()
	}
	c, err := objectcontract.ResolveProducer(obj.GroupVersionKind().GroupKind(), objectcontract.ProducerEvidence{Rendered: true})
	if err != nil {
		return "", err.Error()
	}
	switch c.Deletion {
	case objectcontract.DeleteBackground:
		return metav1.DeletePropagationBackground, ""
	case objectcontract.DeleteForegroundNoPods:
		return metav1.DeletePropagationForeground, ""
	default:
		return "", fmt.Sprintf("the type matrix deletes it %s, not by the operator", c.Deletion)
	}
}

// listAll reads every object of kind in namespace, page by page, straight from the API server.
func (a *Applier) listAll(ctx context.Context, namespace string, kind schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
	var out []unstructured.Unstructured
	cont := ""
	for {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
		if err := a.Reader.List(ctx, list, client.InNamespace(namespace), client.Limit(250), client.Continue(cont)); err != nil {
			return nil, fmt.Errorf("list %s in %s: %w", kind.Kind, namespace, err)
		}
		out = append(out, list.Items...)
		cont = list.GetContinue()
		if cont == "" {
			return out, nil
		}
	}
}

// ConfirmAbsence reports whether nothing of this owner remains in namespace, among every
// object of kinds. It answers only for a closing generation, after which no CREATE or APPLY
// can be admitted to the journal, and only when every recorded operation has evidence of its
// end: a CREATE the API server admitted may still reach storage after the read. An object
// counts as the owner's when it carries any of its marks, or a controller owner reference to
// an object the journal recorded, so derived objects (ReplicaSets, the HPA of a ScaledObject)
// keep absence unconfirmed until they are gone too.
func (a *Applier) ConfirmAbsence(ctx context.Context, namespace string, kinds []schema.GroupVersionKind) (bool, []Residue, error) {
	st, err := a.Journal.State(ctx)
	if err != nil {
		return false, nil, err
	}
	if st.Phase != PhaseClosing || st.Generation != a.Generation {
		return false, nil, fmt.Errorf("%w: journal at generation %d %s, applier at %d", ErrNotClosing, st.Generation, st.Phase, a.Generation)
	}
	open, err := a.Resolve(ctx)
	if err != nil {
		return false, nil, err
	}
	if len(open) > 0 {
		return false, nil, indeterminate(open)
	}
	inv, err := a.Journal.Inventory(ctx)
	if err != nil {
		return false, nil, err
	}
	creates, err := a.Journal.Creates(ctx)
	if err != nil {
		return false, nil, err
	}
	var all []unstructured.Unstructured
	for _, kind := range kinds {
		items, err := a.listAll(ctx, namespace, kind)
		if err != nil {
			return false, nil, err
		}
		all = append(all, items...)
	}
	// The owner's objects, then everything derived from them, transitively (a Pod of a
	// ReplicaSet of a Rollout).
	ours := map[types.UID]string{}
	for uid, rec := range inv {
		if rec.OwnerUID == a.Owner.UID {
			ours[uid] = "recorded by the journal"
		}
	}
	for i := range all {
		if a.marked(&all[i], inv, creates) {
			ours[all[i].GetUID()] = "carries a mark of the owner"
		}
	}
	for grew := true; grew; {
		grew = false
		for i := range all {
			if _, ok := ours[all[i].GetUID()]; ok {
				continue
			}
			for _, ref := range all[i].GetOwnerReferences() {
				if _, ok := ours[ref.UID]; ok {
					ours[all[i].GetUID()] = fmt.Sprintf("derived from %s %s of the owner", ref.Kind, ref.Name)
					grew = true
					break
				}
			}
		}
	}
	var residues []Residue
	for i := range all {
		if reason, ok := ours[all[i].GetUID()]; ok {
			residues = append(residues, Residue{Ref: RefOf(&all[i]), Reason: reason})
		}
	}
	return len(residues) == 0, residues, nil
}
