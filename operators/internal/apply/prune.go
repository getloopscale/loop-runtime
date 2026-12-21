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
	issuances, err := a.observeIssuances(ctx, namespace, l, inv)
	if err != nil {
		return nil, err
	}
	var residues []Residue
	issuedSecrets := map[types.UID]bool{}
	for _, st := range issuances {
		if st.secret == nil {
			continue
		}
		issuedSecrets[st.secret.GetUID()] = true
		switch {
		case st.remove:
			if err := a.deleteIssued(ctx, st); err != nil {
				return residues, err
			}
		case st.residue != "":
			residues = append(residues, Residue{Ref: RefOf(st.secret), Reason: st.residue})
		}
	}
	for i := len(l.items) - 1; i >= 0; i-- {
		item := &l.items[i]
		if issuedSecrets[item.GetUID()] {
			continue
		}
		if !a.marked(item, inv, creates) || keep[IdentityOf(item)] {
			continue
		}
		propagation, reason := a.authorizeDelete(inv, item)
		if reason == "" {
			if p, ok := served[item.GetUID()]; ok {
				reason = "protected as " + p.String()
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

// issuanceState is what a recorded issuance is now.
type issuanceState struct {
	iss    Issuance
	secret *unstructured.Unstructured
	// residue is why the Secret is left and keeps absence unconfirmed; empty when nothing
	// is left or the Secret is deleted.
	residue string
	// remove: the Secret is proven issued for a Certificate of the owner that is gone, and
	// nothing else claims it.
	remove bool
	// done: nothing is left of the issuance; its record is dropped.
	done bool
}

// observeIssuances brings the recorded issuances of namespace up to date with what is
// listed. A Certificate of the owner still listed gets its issuance recorded (Apply records
// it before; this covers one written by an earlier version). A Secret is bound to an issuance
// only on evidence independent of anything a copy carries: cert-manager's issuing field
// manager in its managed fields, the Certificate's annotation, no other owner's mark or
// reference, and no other live Certificate naming it. Without that evidence, a Secret whose
// Certificate is gone is a residue of indeterminate identity, never deleted.
func (a *Applier) observeIssuances(ctx context.Context, namespace string, l *listing, inv map[types.UID]Record) ([]issuanceState, error) {
	secrets := map[string]*unstructured.Unstructured{}
	namers := map[string][]*unstructured.Unstructured{}
	for i := range l.items {
		item := &l.items[i]
		switch item.GroupVersionKind().GroupKind() {
		case schema.GroupKind{Kind: "Secret"}:
			secrets[item.GetName()] = item
		case gkCertificate:
			name, _, _ := unstructured.NestedString(item.Object, "spec", "secretName")
			namers[name] = append(namers[name], item)
			if rec, ok := inv[item.GetUID()]; ok && rec.OwnerUID == a.Owner.UID && name != "" {
				if err := a.Journal.ExpectIssuance(ctx, issuanceOf(item, name)); err != nil {
					return nil, err
				}
			}
		}
	}
	recorded, err := a.Journal.Issuances(ctx, namespace)
	if err != nil {
		return nil, err
	}
	var out []issuanceState
	var done []Issuance
	for _, iss := range recorded {
		st := issuanceState{iss: iss, secret: secrets[iss.SecretName]}
		_, certLives := l.byUID[iss.CertificateUID]
		switch {
		case st.secret == nil && !certLives:
			st.done = true
		case st.secret == nil:
		default:
			reason := a.issuedEvidence(st.secret, iss, namers[iss.SecretName])
			if reason != "" && iss.SecretUID != "" && st.secret.GetUID() != iss.SecretUID && l.byUID[iss.SecretUID] == nil && !certLives {
				// The Secret bound to it is gone, and the one of that name now is not proven
				// to come from this Certificate: nothing of the issuance is left.
				st.done = true
				done = append(done, iss)
				out = append(out, issuanceState{iss: iss, done: true})
				continue
			}
			switch {
			case reason == "" && iss.SecretUID == "":
				if err := a.Journal.BindIssuance(ctx, iss, "", st.secret.GetUID()); err != nil {
					return nil, err
				}
				st.iss.SecretUID = st.secret.GetUID()
			case reason == "" && iss.SecretUID != st.secret.GetUID():
				if l.byUID[iss.SecretUID] != nil {
					reason = fmt.Sprintf("the issuance is bound to Secret UID %s, and %s is another object", iss.SecretUID, st.secret.GetUID())
				} else if err := a.Journal.BindIssuance(ctx, iss, iss.SecretUID, st.secret.GetUID()); err != nil {
					// cert-manager issued it again after the bound Secret went.
					return nil, err
				} else {
					st.iss.SecretUID = st.secret.GetUID()
				}
			}
			switch {
			case reason != "" && !certLives:
				st.residue = "identity indeterminate: " + reason
			case reason != "":
				// The Certificate lives: nothing is deleted yet, and the Certificate itself
				// keeps absence unconfirmed.
			case certLives:
			case st.secret.GetDeletionTimestamp() != nil:
				st.residue = "being deleted"
			default:
				st.remove = true
			}
		}
		if st.done {
			done = append(done, iss)
		}
		out = append(out, st)
	}
	if len(done) > 0 {
		if err := a.Journal.ForgetIssuances(ctx, namespace, done); err != nil {
			return nil, err
		}
	}
	return out, nil
}

var gkCertificate = schema.GroupKind{Group: "cert-manager.io", Kind: "Certificate"}

func issuanceOf(cert *unstructured.Unstructured, secretName string) Issuance {
	return Issuance{Namespace: cert.GetNamespace(), Certificate: cert.GetName(), CertificateUID: cert.GetUID(), SecretName: secretName}
}

// ManagerCertManagerIssuing is the field manager cert-manager v1.21.4's issuing controller
// writes the Secret of a Certificate with. A copy of the Secret's labels and annotations does
// not carry it.
const ManagerCertManagerIssuing = "cert-manager-certificates-issuing"

// issuedEvidence returns why secret is not proven to be the one cert-manager issued for iss,
// or "" when it is.
func (a *Applier) issuedEvidence(secret *unstructured.Unstructured, iss Issuance, namers []*unstructured.Unstructured) string {
	if got := secret.GetAnnotations()[annotationCertificateName]; got != iss.Certificate {
		return fmt.Sprintf("its %s annotation is %q, not %q", annotationCertificateName, got, iss.Certificate)
	}
	issued := false
	for _, e := range secret.GetManagedFields() {
		issued = issued || e.Manager == ManagerCertManagerIssuing
	}
	if !issued {
		return "cert-manager's issuing controller never wrote it"
	}
	if owner, ok := secret.GetLabels()[LabelOwnerUID]; ok && owner != a.Owner.UID {
		return "it carries the mark of owner " + owner
	}
	for _, ref := range secret.GetOwnerReferences() {
		if ref.UID != iss.CertificateUID {
			return fmt.Sprintf("it has an owner reference to %s %s", ref.Kind, ref.Name)
		}
	}
	for _, c := range namers {
		if c.GetUID() != iss.CertificateUID {
			return fmt.Sprintf("Certificate %s (UID %s) names it too", c.GetName(), c.GetUID())
		}
	}
	return ""
}

// annotationCertificateName is the annotation cert-manager v1.21.4 sets on the Secret it
// issues for a Certificate.
const annotationCertificateName = "cert-manager.io/certificate-name"

// deleteIssued deletes the Secret of an issuance whose Certificate is gone, on the UID and
// resourceVersion of the reading that proved it: if anything changed it since, the API server
// refuses.
func (a *Applier) deleteIssued(ctx context.Context, st issuanceState) error {
	c, err := objectcontract.ResolveProducer(st.secret.GroupVersionKind().GroupKind(), objectcontract.ProducerEvidence{IssuedForCertificate: true})
	if err != nil {
		return err
	}
	if c.Deletion != objectcontract.DeleteAfterCertificate {
		return fmt.Errorf("the type matrix deletes %s %s, not after its Certificate", RefOf(st.secret), c.Deletion)
	}
	return a.Delete(ctx, RefOf(st.secret), metav1.DeletePropagationBackground)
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
	issuances, err := a.observeIssuances(ctx, namespace, l, inv)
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
	for _, st := range issuances {
		switch {
		case st.secret == nil:
		case st.residue != "":
			ours[st.secret.GetUID()] = st.residue
		case st.iss.SecretUID == st.secret.GetUID():
			ours[st.secret.GetUID()] = "issued by cert-manager for Certificate " + st.iss.Certificate + " of the owner"
		}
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
