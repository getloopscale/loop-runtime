// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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

// matrixKinds returns every namespaced kind of the type matrix, at the version the platform
// writes. Discovery and the absence check walk all of them, whatever the caller renders.
func matrixKinds() []schema.GroupVersionKind {
	var out []schema.GroupVersionKind
	for _, k := range objectcontract.Kinds() {
		if k.Namespaced {
			out = append(out, schema.GroupVersionKind{Group: k.Group, Version: k.Version, Kind: k.Kind})
		}
	}
	return out
}

// listing is every object of every matrix kind in one namespace.
type listing struct {
	items []unstructured.Unstructured
	byUID map[types.UID]*unstructured.Unstructured
}

func (a *Applier) listMatrix(ctx context.Context, namespace string) (*listing, error) {
	l := &listing{byUID: map[types.UID]*unstructured.Unstructured{}}
	for _, kind := range matrixKinds() {
		items, err := a.listAll(ctx, namespace, kind)
		if err != nil {
			return nil, err
		}
		l.items = append(l.items, items...)
	}
	for i := range l.items {
		l.byUID[l.items[i].GetUID()] = &l.items[i]
	}
	return l, nil
}

// Prune deletes the objects in namespace that this owner created and no longer wants.
// Discovery and authorization are separate steps:
//   - discovery reads every object of every kind of the type matrix, with no label
//     selector, page by page, and keeps the ones with any mark of this owner (owner label, a
//     recorded UID, the annotation of a recorded CREATE), so an object that lost its labels
//     is still seen;
//   - authorization deletes only an object whose UID the journal confirmed for this owner,
//     under the same REST identity, written by no newer revision, without a controller owner
//     reference (a derived object goes with its owner), whose contract lets the operator
//     delete it, and that is not desired. The journal itself refuses, in the conditional
//     update that admits the DELETE, a writer of an older revision and an object in the
//     inventory of a revision still served.
//
// The Secret cert-manager issued for one of the owner's Certificates is deleted once that
// Certificate is gone, by the UID recorded while the Certificate named it. Every object
// discovered and not deleted is returned with the reason.
func (a *Applier) Prune(ctx context.Context, namespace string, desired []Desired) ([]Residue, error) {
	keep := map[objectcontract.ObjectIdentity]bool{}
	for _, d := range desired {
		keep[IdentityOf(d.Object)] = true
	}
	inv, err := a.Journal.Inventory(ctx)
	if err != nil {
		return nil, err
	}
	creates, err := a.Journal.Creates(ctx)
	if err != nil {
		return nil, err
	}
	served, err := a.Journal.Served(ctx)
	if err != nil {
		return nil, err
	}
	l, err := a.listMatrix(ctx, namespace)
	if err != nil {
		return nil, err
	}
	derived, err := a.observeDerived(ctx, l, inv)
	if err != nil {
		return nil, err
	}
	var residues []Residue
	for i := len(l.items) - 1; i >= 0; i-- {
		item := &l.items[i]
		if d, ok := derived[item.GetUID()]; ok {
			if _, parentLives := l.byUID[d.Parent]; parentLives {
				continue // goes once its Certificate is gone
			}
			if err := a.deleteIssued(ctx, item, d); err != nil {
				return residues, err
			}
			continue
		}
		if !a.marked(item, inv, creates) || keep[IdentityOf(item)] {
			continue
		}
		propagation, reason := a.authorizeDelete(inv, item)
		if reason == "" {
			if rev, ok := served[item.GetUID()]; ok {
				reason = fmt.Sprintf("in the inventory of revision %d, still served", rev)
			}
		}
		if reason != "" {
			residues = append(residues, Residue{Ref: RefOf(item), Reason: reason})
			continue
		}
		if err := a.Delete(ctx, RefOf(item), propagation); err != nil {
			return residues, err
		}
	}
	return residues, nil
}

// observeDerived records the derived objects the operator deletes itself and whose link to
// the owner's object can be lost: the Secret cert-manager issues for a Certificate (no owner
// reference). It is recorded while the Certificate, recorded for this owner, names it in
// spec.secretName and the Secret carries that Certificate's annotation. It returns every
// recorded derived object.
func (a *Applier) observeDerived(ctx context.Context, l *listing, inv map[types.UID]Record) (map[types.UID]Derived, error) {
	known, err := a.Journal.DerivedObjects(ctx)
	if err != nil {
		return nil, err
	}
	secrets := map[string]*unstructured.Unstructured{}
	for i := range l.items {
		if l.items[i].GroupVersionKind().GroupKind() == (schema.GroupKind{Kind: "Secret"}) {
			secrets[l.items[i].GetName()] = &l.items[i]
		}
	}
	var fresh []Derived
	for i := range l.items {
		cert := &l.items[i]
		if cert.GroupVersionKind().GroupKind() != (schema.GroupKind{Group: "cert-manager.io", Kind: "Certificate"}) {
			continue
		}
		if rec, ok := inv[cert.GetUID()]; !ok || rec.OwnerUID != a.Owner.UID {
			continue
		}
		name, _, _ := unstructured.NestedString(cert.Object, "spec", "secretName")
		secret, ok := secrets[name]
		if !ok || secret.GetAnnotations()[annotationCertificateName] != cert.GetName() {
			continue
		}
		if _, ok := known[secret.GetUID()]; ok {
			continue
		}
		d := Derived{Ref: RefOf(secret), Parent: cert.GetUID()}
		d.Ref.ResourceVersion = ""
		fresh = append(fresh, d)
		known[secret.GetUID()] = d
	}
	if len(fresh) > 0 {
		if err := a.Journal.RecordDerived(ctx, fresh); err != nil {
			return nil, err
		}
	}
	var gone []types.UID
	for uid := range known {
		if _, ok := l.byUID[uid]; !ok {
			gone = append(gone, uid)
			delete(known, uid)
		}
	}
	if len(gone) > 0 {
		if err := a.Journal.ForgetDerived(ctx, gone); err != nil {
			return nil, err
		}
	}
	return known, nil
}

// annotationCertificateName is the annotation cert-manager v1.21.4 sets on the Secret it
// issues for a Certificate.
const annotationCertificateName = "cert-manager.io/certificate-name"

// deleteIssued deletes a Secret cert-manager issued for a Certificate of the owner that is
// gone, on condition that it is still the UID recorded and the resourceVersion read. Once
// gone, its record is dropped.
func (a *Applier) deleteIssued(ctx context.Context, secret *unstructured.Unstructured, d Derived) error {
	c, err := objectcontract.ResolveProducer(secret.GroupVersionKind().GroupKind(), objectcontract.ProducerEvidence{IssuedForCertificate: true})
	if err != nil {
		return err
	}
	if c.Deletion != objectcontract.DeleteAfterCertificate {
		return fmt.Errorf("the type matrix deletes %s %s, not after its Certificate", RefOf(secret), c.Deletion)
	}
	if secret.GetDeletionTimestamp() == nil {
		if err := a.Delete(ctx, RefOf(secret), metav1.DeletePropagationBackground); err != nil {
			return err
		}
	}
	return nil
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
// A kind the API server does not serve, or a listing that cannot be completed (its continue
// token expired), leaves what is in the namespace unknown: the error says it is
// indeterminate, never "nothing there".
func (a *Applier) listAll(ctx context.Context, namespace string, kind schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
	var out []unstructured.Unstructured
	cont := ""
	for {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
		err := a.Reader.List(ctx, list, client.InNamespace(namespace), client.Limit(listPage), client.Continue(cont))
		switch {
		case meta.IsNoMatchError(err), apierrors.IsNotFound(err):
			return nil, fmt.Errorf("%w: %s is not served, so what it holds in %s is unknown: %v", ErrIndeterminate, kind, namespace, err)
		case apierrors.IsResourceExpired(err), apierrors.IsGone(err):
			return nil, fmt.Errorf("%w: the listing of %s in %s could not be completed: %v", ErrIndeterminate, kind.Kind, namespace, err)
		case err != nil:
			return nil, fmt.Errorf("list %s in %s: %w", kind.Kind, namespace, err)
		}
		out = append(out, list.Items...)
		cont = list.GetContinue()
		if cont == "" {
			return out, nil
		}
	}
}

// listPage is the page size of a listing.
const listPage = 250

// ConfirmAbsence reports whether nothing of this owner remains in namespace, among every
// object of every kind of the type matrix. It answers only for a closing generation, after
// which no CREATE or APPLY can be admitted to the journal, and only when every recorded
// operation has evidence of its end: a CREATE the API server admitted may still reach storage
// after the read. An object counts as the owner's when it carries any of its marks, was
// recorded as derived from one of its objects, or has an owner reference to one of them;
// derived objects (ReplicaSets, Pods, the HPA of a ScaledObject, the Secret of a Certificate)
// keep absence unconfirmed until they are gone too. An object whose controller is gone and
// that the garbage collector has not removed yet also counts: nothing tells whose it was.
func (a *Applier) ConfirmAbsence(ctx context.Context, namespace string) (bool, []Residue, error) {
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
	l, err := a.listMatrix(ctx, namespace)
	if err != nil {
		return false, nil, err
	}
	derived, err := a.observeDerived(ctx, l, inv)
	if err != nil {
		return false, nil, err
	}
	// The owner's objects, then everything derived from them, transitively (a Pod of a
	// ReplicaSet of a Rollout).
	ours := map[types.UID]string{}
	for uid, rec := range inv {
		if rec.OwnerUID == a.Owner.UID {
			ours[uid] = "recorded by the journal"
		}
	}
	for uid := range derived {
		ours[uid] = "recorded as derived from an object of the owner"
	}
	all := l.items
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
	for i := range all {
		if _, ok := ours[all[i].GetUID()]; ok {
			continue
		}
		if ctrl := metav1.GetControllerOfNoCopy(&all[i]); ctrl != nil {
			if _, lives := l.byUID[ctrl.UID]; !lives {
				ours[all[i].GetUID()] = fmt.Sprintf("its controller %s %s is gone and the garbage collector has not removed it", ctrl.Kind, ctrl.Name)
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
