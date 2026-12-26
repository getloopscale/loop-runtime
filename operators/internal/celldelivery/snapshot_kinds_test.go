// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// withObject is the fixture with one more object under its first workload root, in the
// order the format requires.
func withObject(t *testing.T, apiVersion, kind, name string, extra map[string]any) []byte {
	t.Helper()
	s, err := celldelivery.ParseSnapshot(oneFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	root := ""
	for _, r := range s.Roots {
		if r.Unit == "workload" {
			root = r.Name
			break
		}
	}
	if root == "" {
		t.Fatal("the fixture has no workload root")
	}
	m := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "namespace": "ns"}}
	for k, v := range extra {
		m[k] = v
	}
	s.Objects = append(s.Objects, celldelivery.SnapshotObject{Root: root, Manifest: m})
	slices.SortFunc(s.Objects, func(a, b celldelivery.SnapshotObject) int {
		ua, ub := unstructured.Unstructured{Object: a.Manifest}, unstructured.Unstructured{Object: b.Manifest}
		for _, c := range [][2]string{{a.Root, b.Root}, {ua.GetAPIVersion(), ub.GetAPIVersion()}, {ua.GetKind(), ub.GetKind()}, {ua.GetName(), ub.GetName()}} {
			if d := strings.Compare(c[0], c[1]); d != 0 {
				return d
			}
		}
		return 0
	})
	raw, err := celldelivery.EncodeSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A snapshot holds only the kinds the renderer emits, at the version the type matrix pins.
// A Secret is refused when the snapshot is read, before the operator applies any object of
// the revision (releaseapply stalls it as SnapshotInvalid), so a value never reaches the
// cell through a release.
func TestASnapshotWithASecretHasNoEffect(t *testing.T) {
	refused := map[string][]byte{
		"a Secret": withObject(t, "v1", "Secret", "shop-api-values", map[string]any{
			"stringData": map[string]any{"DATABASE_URL": "postgres://user:pass@db/shop"}}),
		"a ConfigMap, which a platform controller writes": withObject(t, "v1", "ConfigMap", "shop-api-config", nil),
		"a ReplicaSet, which a controller derives":        withObject(t, "apps/v1", "ReplicaSet", "shop-api-rs", nil),
		"a kind the matrix does not register":             withObject(t, "v1", "ServiceAccount", "shop-api-sa", nil),
		"a rendered kind at another version":              withObject(t, "apps/v1beta2", "Deployment", "shop-api-old", nil),
		"a rendered kind of another group":                withObject(t, "example.com/v1", "Deployment", "shop-api-other", nil),
	}
	for name, raw := range refused {
		_, err := celldelivery.ParseSnapshot(raw)
		if !errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), "the renderer does not emit") {
			t.Errorf("%s: ParseSnapshot = %v, want ErrSnapshotInvalid naming a kind the renderer does not emit", name, err)
		}
	}
}

// The ExternalSecret of a pinned secret version is a kind the renderer emits.
func TestASnapshotHoldsTheExternalSecretOfAPinnedVersion(t *testing.T) {
	raw := withObject(t, "external-secrets.io/v1", "ExternalSecret", "shop-api-secrets-0b7e4f7a-2d1c-4c3e-9a51-7f0e6d1c2b3a", nil)
	if _, err := celldelivery.ParseSnapshot(raw); err != nil {
		t.Fatalf("ParseSnapshot: %v", err)
	}
}
