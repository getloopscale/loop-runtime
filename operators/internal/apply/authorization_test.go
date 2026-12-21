// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func deleteOp(id string, uid types.UID, revision int64) Operation {
	o := op(id, OpDelete, 1)
	o.Ref.UID = uid
	o.Revision = revision
	return o
}

// Codex on #1074: the inventories a prune must leave alone were a snapshot its caller passed,
// and Begin checked only the generation. The journal now refuses, in the conditional update
// that admits it, a DELETE of an object a revision still served needs, and any operation of
// a writer older than the newest revision that began one.
func TestJournalRefusesADeleteOfAServedObjectAndAStaleWriter(t *testing.T) {
	ctx := context.Background()
	j := newJournal(t, fake.NewClientBuilder().Build())
	if err := j.Serve(ctx, 1, []types.UID{"u-served"}); err != nil {
		t.Fatal(err)
	}
	if err := j.Begin(ctx, deleteOp("d1", "u-served", 2)); !errors.Is(err, ErrProtected) {
		t.Errorf("DELETE of a served object: err = %v, want ErrProtected", err)
	}
	if err := j.Begin(ctx, deleteOp("d2", "u-other", 2)); err != nil {
		t.Fatalf("DELETE of an object nobody serves: %v", err)
	}
	if err := j.Begin(ctx, deleteOp("d3", "u-other-2", 1)); !errors.Is(err, ErrStaleRevision) {
		t.Errorf("an operation of revision 1 after revision 2 began: err = %v, want ErrStaleRevision", err)
	}
	if err := j.Retire(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := j.Begin(ctx, deleteOp("d4", "u-served", 2)); err != nil {
		t.Errorf("DELETE once revision 1 retired: %v", err)
	}
}

// The protection lands between the DELETE's read of the journal and its write: the write
// conflicts, Begin decides again on what is stored and refuses.
func TestServeAndDeleteAreSerializedOnTheJournal(t *testing.T) {
	ctx := context.Background()
	var other *ConfigMapJournal
	served := false
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			cm, ok := obj.(*corev1.ConfigMap)
			if ok && !served && cm.Data[prefixPending+"late"] != "" {
				served = true
				if err := other.Serve(ctx, 1, []types.UID{"u-target"}); err != nil {
					return err
				}
			}
			return cl.Update(ctx, obj, opts...)
		},
	}).Build()
	j := newJournal(t, c)
	other = &ConfigMapJournal{Client: c, Reader: c, Namespace: j.Namespace, Name: j.Name}
	err := j.Begin(ctx, deleteOp("late", "u-target", 2))
	if !served {
		t.Fatal("the interleaving did not happen")
	}
	if !errors.Is(err, ErrProtected) {
		t.Fatalf("DELETE that read no protection while one landed: err = %v, want ErrProtected", err)
	}
}

// A kind the API server does not serve, or a listing whose continue token expired, leaves
// the namespace's content unknown: absence is indeterminate, never confirmed.
func TestAbsenceIsIndeterminateWhenTheListingIsIncomplete(t *testing.T) {
	ctx := context.Background()
	for name, fail := range map[string]func(schema.GroupVersionKind) error{
		"kind not served": func(gvk schema.GroupVersionKind) error {
			return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
		},
		"continue token expired": func(gvk schema.GroupVersionKind) error {
			return apierrors.NewResourceExpired("the continue token is too old")
		},
	} {
		c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if u, ok := list.(*unstructured.UnstructuredList); ok && u.GroupVersionKind().Group == "http.keda.sh" {
					gvk := u.GroupVersionKind()
					gvk.Kind = "HTTPScaledObject"
					return fail(gvk)
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()
		j := newJournal(t, c)
		a := &Applier{Writer: c, Reader: c, Journal: j, Owner: Owner{UID: testOwner, Revision: 1}, Generation: 1}
		if err := j.Close(ctx, 1); err != nil {
			t.Fatal(err)
		}
		absent, _, err := a.ConfirmAbsence(ctx, "env")
		if absent || !errors.Is(err, ErrIndeterminate) {
			t.Errorf("%s: absent=%v err=%v, want indeterminate", name, absent, err)
		}
	}
}

// A Pod with no mark of the owner, whose ReplicaSet is already gone, is not linked to the
// owner any more; until the garbage collector removes it, absence stays unconfirmed.
func TestAbsenceCountsAnObjectWhoseControllerIsGone(t *testing.T) {
	ctx := context.Background()
	a, c := pruneFixture(t, nil, nil)
	yes := true
	pod := &unstructured.Unstructured{}
	pod.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Pod"})
	pod.SetNamespace("env")
	pod.SetName("web-x")
	pod.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-rs", UID: "u-gone", Controller: &yes}})
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := a.Journal.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	absent, residues, err := a.ConfirmAbsence(ctx, "env")
	if err != nil || absent || len(residues) != 1 {
		t.Errorf("absent=%v residues=%v err=%v, want the orphan Pod", absent, residues, err)
	}
}

// The Secret cert-manager issues for a Certificate has no owner reference. It is recorded
// while the owner's Certificate names it, stays while the Certificate lives, keeps absence
// unconfirmed, and is deleted by its recorded UID once the Certificate is gone.
func TestCertificateSecretGoesOnlyAfterItsCertificate(t *testing.T) {
	ctx := context.Background()
	gvkCert := schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
	gvkSecret := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	cert := child{gvk: gvkCert, name: "web-tls", uid: "u-cert", labelled: true, revision: "1"}.object()
	cert.Object["spec"] = map[string]any{"secretName": "web-tls"}
	a, c := pruneFixture(t, nil, []*Record{record(gvkCert, "certificates", "web-tls", "u-cert", 1)})
	if err := c.Create(ctx, cert); err != nil {
		t.Fatal(err)
	}
	secret := child{gvk: gvkSecret, name: "web-tls", uid: "u-secret"}.object()
	secret.SetAnnotations(map[string]string{annotationCertificateName: "web-tls"})
	if err := c.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	// Another Secret whose annotation names another Certificate is not the owner's.
	other := child{gvk: gvkSecret, name: "other", uid: "u-other"}.object()
	other.SetAnnotations(map[string]string{annotationCertificateName: "someone-else"})
	if err := c.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	exists := func(name string) bool {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvkSecret)
		return c.Get(ctx, client.ObjectKey{Namespace: "env", Name: name}, u) == nil
	}
	desired := []Desired{{Object: child{gvk: gvkCert, name: "web-tls"}.object()}}
	if _, err := a.Prune(ctx, "env", desired); err != nil {
		t.Fatal(err)
	}
	if !exists("web-tls") {
		t.Fatal("the Secret was deleted while its Certificate lives")
	}
	derived, err := a.Journal.DerivedObjects(ctx)
	if err != nil || len(derived) != 1 || derived["u-secret"].Parent != "u-cert" {
		t.Fatalf("derived %v (err %v), want the Secret recorded under the Certificate", derived, err)
	}

	// The Certificate goes, its record stays: the Secret is now deleted by its UID.
	if err := c.Delete(ctx, cert); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Prune(ctx, "env", nil); err != nil {
		t.Fatal(err)
	}
	if exists("web-tls") {
		t.Error("the Secret of a Certificate that is gone stays")
	}
	if !exists("other") {
		t.Error("a Secret of another Certificate was deleted")
	}
}

// While the Certificate is gone and its Secret still there, absence is not confirmed.
func TestAbsenceCountsTheSecretOfACertificateThatIsGone(t *testing.T) {
	ctx := context.Background()
	gvkSecret := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	a, c := pruneFixture(t, []child{{gvk: gvkSecret, name: "web-tls", uid: "u-secret"}}, nil)
	ref := ObjectRef{GVK: gvkSecret, Namespace: "env", Name: "web-tls", UID: "u-secret"}
	if err := a.Journal.RecordDerived(ctx, []Derived{{Ref: ref, Parent: "u-cert"}}); err != nil {
		t.Fatal(err)
	}
	_ = c
	if err := a.Journal.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	absent, residues, err := a.ConfirmAbsence(ctx, "env")
	if err != nil || absent || len(residues) != 1 {
		t.Errorf("absent=%v residues=%v err=%v, want the Secret", absent, residues, err)
	}
}
