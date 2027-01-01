// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
)

// certificateCRD is cert-manager's Certificate, with no schema of its own.
func certificateCRD() *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "certificates.cert-manager.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "cert-manager.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "certificates", Singular: "certificate", Kind: "Certificate", ListKind: "CertificateList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
			}},
		},
	}
}

// withCertificate is snapshot with the app's Certificate hanging from root. The cell keeps a
// Certificate's name from one revision to the next.
func withCertificate(t *testing.T, snapshot []byte, namespace, root string) []byte {
	t.Helper()
	snap, err := celldelivery.ParseSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	snap.Objects = append(snap.Objects, celldelivery.SnapshotObject{Root: root, Manifest: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"name": "tls-app", "namespace": namespace},
		"spec": map[string]any{"secretName": "tls-app", "dnsNames": []any{appHost},
			"issuerRef": map[string]any{"name": "issuer", "kind": "ClusterIssuer"}},
	}})
	// The snapshot holds its objects sorted by root, apiVersion, kind and name.
	key := func(o celldelivery.SnapshotObject) string {
		u := unstructured.Unstructured{Object: o.Manifest}
		return strings.Join([]string{o.Root, u.GetAPIVersion(), u.GetKind(), u.GetName()}, "\x00")
	}
	slices.SortFunc(snap.Objects, func(a, b celldelivery.SnapshotObject) int { return strings.Compare(key(a), key(b)) })
	b, err := celldelivery.EncodeSnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A revision whose routes change, as a pause's do, gets a routes root of its own, and the cell
// applies the Certificate it keeps by name only on the root that controls it (#2055). Hung
// from the component's root, which every revision of the component shares, the Certificate
// goes on past the second revision, still the same object. A revision rendered before the
// API moved it there hangs it from the routes root: the component's root of the next revision
// takes it from there, once, with the same object. Hung from a routes root in both, the
// second revision finds it controlled by the routes root of the first and stalls.
func TestARevisionWithRoutesOfItsOwnKeepsTheCertificateOfItsComponent(t *testing.T) {
	for _, c := range []struct {
		name     string
		from, to string
		stall    bool
	}{
		{"on the component's root", "app", "app", false},
		{"moved from the routes root to the component's root", "app-routes", "app", false},
		{"on the routes root", "app-routes", "app-routes", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := componentOf(t, func(ns string) []byte { return withCertificate(t, componentSnapshot(t, ns, true), ns, c.from) }, nil)
			f.passes(t)
			ctx, env, ns := context.Background(), releaseapply.Environment(f.release), f.release.Namespace
			cert := &unstructured.Unstructured{}
			cert.SetGroupVersionKind(schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"})
			if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "tls-app"}, cert); err != nil {
				t.Fatalf("the first revision's Certificate: %v", err)
			}
			uid := cert.GetUID()
			if err := f.roots.Confirm(ctx, env, f.applier.Generation, 1); err != nil {
				t.Fatalf("confirm revision 1: %v", err)
			}
			next := withImage(t, componentSnapshot(t, ns, true), "registry.example/app@sha256:"+strings.Repeat("b", 64), true)
			f.deliver(t, 2, withCertificate(t, next, ns, c.to))
			var stalled *metav1.Condition
			for range 10 {
				if _, err := f.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: f.key}); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				st := read(t, f.key).Status
				if s := meta.FindStatusCondition(st.Conditions, loopruntimev1.TypeStalled); s != nil && s.Status == metav1.ConditionTrue {
					stalled = s
					break
				}
				if len(st.Components) == 1 && st.Components[0].Revision == 2 {
					break
				}
			}
			rec := f.record(t)
			if rec.Snapshots[2]["app-routes"] == rec.Snapshots[1]["app-routes"] {
				t.Fatalf("record snapshots %v, want revision 2 under a routes root of its own", rec.Snapshots)
			}
			if c.stall {
				if stalled == nil || stalled.Reason != releaseapply.ReasonObjectNotOwned || !strings.Contains(stalled.Message, "tls-app") {
					t.Fatalf("revision 2 stalled on %+v, want %s on the Certificate the first revision's routes root controls", stalled, releaseapply.ReasonObjectNotOwned)
				}
				return
			}
			if stalled != nil {
				t.Fatalf("revision 2 stalled: %s: %s", stalled.Reason, stalled.Message)
			}
			if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "tls-app"}, cert); err != nil {
				t.Fatalf("the Certificate after revision 2: %v", err)
			}
			ref := metav1.GetControllerOfNoCopy(cert)
			if cert.GetUID() != uid || ref == nil || ref.Kind != "OwnershipRoot" || ref.Name != rec.Snapshots[2]["app"] || len(cert.GetOwnerReferences()) != 1 {
				t.Fatalf("the Certificate is %s with owners %+v, want %s, the first revision's, controlled by the component's root %s alone",
					cert.GetUID(), cert.GetOwnerReferences(), uid, rec.Snapshots[2]["app"])
			}
			// Given up, the candidate leaves the Certificate where it is: the component's root
			// stays, with the confirmed revision, and the restore deletes nothing the confirmed
			// revision declares, wherever it hangs.
			if err := f.applier.Abandon(ctx, read(t, f.key), 2); err != nil {
				t.Fatalf("abandon revision 2: %v", err)
			}
			if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "tls-app"}, cert); err != nil {
				t.Fatalf("the Certificate after revision 2 was given up: %v", err)
			}
			if cert.GetUID() != uid || cert.GetDeletionTimestamp() != nil {
				t.Fatalf("after revision 2 was given up the Certificate is %s, deleting at %v, want %s still there", cert.GetUID(), cert.GetDeletionTimestamp(), uid)
			}
		})
	}
}
