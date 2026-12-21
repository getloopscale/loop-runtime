// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var (
	gvkCertTest   = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
	gvkSecretTest = schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
)

// certificate is a Certificate of the owner, recorded by the journal, naming secretName.
func certificate(name, uid, secretName string) *unstructured.Unstructured {
	cert := child{gvk: gvkCertTest, name: name, uid: uid, labelled: true, revision: "1"}.object()
	cert.Object["spec"] = map[string]any{"secretName": secretName}
	return cert
}

// issuedSecret is a Secret as cert-manager writes it: the Certificate's annotation and the
// issuing controller's field manager. A copy has the annotation and no such manager.
func issuedSecret(name, uid, certName string, byCertManager bool) *unstructured.Unstructured {
	s := child{gvk: gvkSecretTest, name: name, uid: uid}.object()
	s.SetAnnotations(map[string]string{annotationCertificateName: certName})
	manager := "kubectl-client-side-apply"
	if byCertManager {
		manager = ManagerCertManagerIssuing
	}
	s.SetAnnotations(map[string]string{annotationCertificateName: certName, testManagerAnnotation: manager})
	return s
}

// testManagerAnnotation carries, in these tests only, the field manager a Secret was written
// by: the fake client drops managed fields, so issuanceClient puts it back on every read.
const testManagerAnnotation = "test.loopscale.dev/manager"

func withManager(u *unstructured.Unstructured) {
	if m, ok := u.GetAnnotations()[testManagerAnnotation]; ok {
		u.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: m, Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1"}})
	}
}

func issuanceFixture(t *testing.T, records []*Record) (*Applier, client.Client) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := cl.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if u, ok := obj.(*unstructured.Unstructured); ok {
				withManager(u)
			}
			return nil
		},
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := cl.List(ctx, list, opts...); err != nil {
				return err
			}
			if u, ok := list.(*unstructured.UnstructuredList); ok {
				for i := range u.Items {
					withManager(&u.Items[i])
				}
			}
			return nil
		},
	}).Build()
	return pruneFixtureWith(t, c, nil, records)
}

func secretExists(t *testing.T, c client.Client, name string) types.UID {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvkSecretTest)
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "env", Name: name}, u); err != nil {
		return ""
	}
	return u.GetUID()
}

func create(t *testing.T, c client.Client, objs ...*unstructured.Unstructured) {
	t.Helper()
	for _, o := range objs {
		if err := c.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
}

// The Secret cert-manager issues for a Certificate has no owner reference. It is bound while
// the owner's Certificate lives, stays while it lives, and is deleted by its bound UID once
// the Certificate is gone; a Secret of another Certificate is never touched.
func TestCertificateSecretGoesOnlyAfterItsCertificate(t *testing.T) {
	ctx := context.Background()
	a, c := issuanceFixture(t, []*Record{record(gvkCertTest, "certificates", "web-tls", "u-cert", 1)})
	cert := certificate("web-tls", "u-cert", "web-tls")
	create(t, c, cert, issuedSecret("web-tls", "u-secret", "web-tls", true), issuedSecret("other", "u-other", "someone-else", true))
	desired := []Desired{{Object: child{gvk: gvkCertTest, name: "web-tls"}.object()}}
	if _, err := a.Prune(ctx, "env", desired); err != nil {
		t.Fatal(err)
	}
	if secretExists(t, c, "web-tls") == "" {
		t.Fatal("the Secret was deleted while its Certificate lives")
	}
	iss, err := a.Journal.Issuances(ctx, "env")
	if err != nil || len(iss) != 1 || iss[0].SecretUID != "u-secret" {
		t.Fatalf("issuances %+v (err %v), want the Secret bound to the Certificate", iss, err)
	}
	if err := c.Delete(ctx, cert); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Prune(ctx, "env", nil); err != nil {
		t.Fatal(err)
	}
	if secretExists(t, c, "web-tls") != "" {
		t.Error("the Secret of a Certificate that is gone stays")
	}
	if secretExists(t, c, "other") == "" {
		t.Error("a Secret of another Certificate was deleted")
	}
}

// Codex, third review of #1074: a Secret with the Certificate's annotation copied onto it was
// recorded and later deleted. The annotation is not evidence: without cert-manager's issuing
// manager the Secret is never bound, never deleted, and once the Certificate is gone it is a
// residue of indeterminate identity.
func TestACopiedAnnotationIsNotEvidenceOfIssuance(t *testing.T) {
	ctx := context.Background()
	a, c := issuanceFixture(t, []*Record{record(gvkCertTest, "certificates", "web-tls", "u-cert", 1)})
	cert := certificate("web-tls", "u-cert", "web-tls")
	create(t, c, cert, issuedSecret("web-tls", "u-copy", "web-tls", false))
	if _, err := a.Prune(ctx, "env", []Desired{{Object: child{gvk: gvkCertTest, name: "web-tls"}.object()}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, cert); err != nil {
		t.Fatal(err)
	}
	residues, err := a.Prune(ctx, "env", nil)
	if err != nil {
		t.Fatal(err)
	}
	if secretExists(t, c, "web-tls") == "" {
		t.Fatal("a Secret with a copied annotation was deleted")
	}
	if len(residues) != 1 || residues[0].Ref.Name != "web-tls" {
		t.Errorf("residues %v, want the Secret of indeterminate identity", residues)
	}
}

// A Secret bound to the owner's Certificate is named by a new, live Certificate of someone
// else; the owner's Certificate then goes. The bond is checked again before the DELETE: the
// Secret is left.
func TestABoundSecretClaimedByALiveCertificateIsLeft(t *testing.T) {
	ctx := context.Background()
	a, c := issuanceFixture(t, []*Record{record(gvkCertTest, "certificates", "web-tls", "u-cert", 1)})
	cert := certificate("web-tls", "u-cert", "shared")
	create(t, c, cert, issuedSecret("shared", "u-secret", "web-tls", true))
	if _, err := a.Prune(ctx, "env", []Desired{{Object: child{gvk: gvkCertTest, name: "web-tls"}.object()}}); err != nil {
		t.Fatal(err)
	}
	theirs := child{gvk: gvkCertTest, name: "theirs", uid: "u-theirs"}.object()
	theirs.Object["spec"] = map[string]any{"secretName": "shared"}
	create(t, c, theirs)
	if err := c.Delete(ctx, cert); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Prune(ctx, "env", nil); err != nil {
		t.Fatal(err)
	}
	if secretExists(t, c, "shared") == "" {
		t.Error("a Secret another live Certificate names was deleted")
	}
}

// The Certificate goes before any prune read its Secret. The issuance was recorded when the
// Certificate was applied, so the Secret still keeps absence unconfirmed.
func TestAnIssuanceRecordedAtApplyOutlivesItsCertificate(t *testing.T) {
	ctx := context.Background()
	a, c := issuanceFixture(t, []*Record{record(gvkCertTest, "certificates", "web-tls", "u-cert", 1)})
	// Created by an earlier revision with the same content, so the apply changes nothing.
	live := child{gvk: gvkCertTest, name: "web-tls", uid: "u-cert", labelled: true, revision: "10"}.object()
	live.Object["spec"] = map[string]any{"secretName": "web-tls"}
	create(t, c, live)
	want := child{gvk: gvkCertTest, name: "web-tls"}.object()
	want.Object["spec"] = map[string]any{"secretName": "web-tls"}
	if _, err := a.Apply(ctx, Desired{Object: want}); err != nil {
		t.Fatal(err)
	}
	if iss, err := a.Journal.Issuances(ctx, "env"); err != nil || len(iss) != 1 {
		t.Fatalf("issuances after the apply: %+v (%v), want the Certificate's", iss, err)
	}
	create(t, c, issuedSecret("web-tls", "u-secret", "web-tls", true))
	if err := c.Delete(ctx, live); err != nil {
		t.Fatal(err)
	}
	if err := a.Journal.Close(ctx, 1); err != nil {
		t.Fatal(err)
	}
	absent, residues, err := a.ConfirmAbsence(ctx, "env")
	if err != nil || absent || len(residues) != 1 || residues[0].Ref.Name != "web-tls" {
		t.Errorf("absent=%v residues=%v err=%v, want the Secret", absent, residues, err)
	}
}

// Issuances are only ever dropped for the namespace that was listed: a prune of one
// namespace, where the Secret of another namespace is of course not listed, keeps it.
func TestIssuancesOfAnotherNamespaceAreKept(t *testing.T) {
	ctx := context.Background()
	a, _ := issuanceFixture(t, nil)
	other := Issuance{Namespace: "other", Certificate: "web-tls", CertificateUID: "u-cert", SecretName: "web-tls"}
	if err := a.Journal.ExpectIssuance(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := a.Journal.BindIssuance(ctx, other, "", "u-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Prune(ctx, "env", nil); err != nil {
		t.Fatal(err)
	}
	if err := a.Journal.ForgetIssuances(ctx, "env", []Issuance{other}); err != nil {
		t.Fatal(err)
	}
	kept, err := a.Journal.Issuances(ctx, "other")
	if err != nil || len(kept) != 1 {
		t.Errorf("issuances of namespace other: %+v (%v), want the one recorded", kept, err)
	}
}
