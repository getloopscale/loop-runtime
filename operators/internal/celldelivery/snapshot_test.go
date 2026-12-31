// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// snapshotDir holds the snapshots the API's renderer writes, one per modality: the API's
// test writes them, and this one reads them as the cell does.
var snapshotDir = filepath.Join("..", "..", "..", "api", "internal", "manifests", "testdata", "cell-snapshot")

func fixtures(t *testing.T) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(snapshotDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatalf("no snapshot fixture in %s", snapshotDir)
	}
	out := map[string][]byte{}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = raw
	}
	return out
}

// Every shared fixture is the snapshot its recorded digest names, and the cell reads it
// back to the same bytes: a fixture edited by hand, or an encoding that drifted on either
// side, fails here.
func TestSharedSnapshotsAreReadByTheCell(t *testing.T) {
	for name, raw := range fixtures(t) {
		t.Run(name, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join(snapshotDir, name+".sha256"))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(raw)
			if got := hex.EncodeToString(sum[:]); got != strings.TrimSpace(string(want)) {
				t.Fatalf("%s hashes to %s, its .sha256 records %s", name, got, strings.TrimSpace(string(want)))
			}
			s, err := celldelivery.ParseSnapshot(raw)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				b, err := celldelivery.EncodeSnapshot(s)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(b, raw) {
					t.Fatalf("encoding the parsed %s gives other bytes", name)
				}
			}
		})
	}
}

func oneFixture(t *testing.T) []byte {
	t.Helper()
	for _, raw := range fixtures(t) {
		return raw
	}
	return nil
}

// A snapshot of a schema version the cell does not read is refused before anything of it is
// used, and so is one that names no version.
func TestSnapshotOfAnotherSchemaVersionIsRefused(t *testing.T) {
	raw := oneFixture(t)
	for name, b := range map[string][]byte{
		"version 2":  bytes.Replace(raw, []byte(`{"schemaVersion":1,`), []byte(`{"schemaVersion":2,`), 1),
		"version 0":  bytes.Replace(raw, []byte(`{"schemaVersion":1,`), []byte(`{"schemaVersion":0,`), 1),
		"no version": bytes.Replace(raw, []byte(`{"schemaVersion":1,`), []byte(`{`), 1),
	} {
		if bytes.Equal(b, raw) {
			t.Fatalf("%s: the fixture does not start with schemaVersion 1", name)
		}
		if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotVersion) {
			t.Errorf("%s: %v, want ErrSnapshotVersion", name, err)
		}
	}
}

// Each rule of the format refuses a snapshot that breaks it, and only that rule is broken:
// every case starts from a valid snapshot.
func TestSnapshotThatBreaksTheFormatIsRefused(t *testing.T) {
	base, err := celldelivery.ParseSnapshot(oneFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(base.Roots) < 2 || len(base.Objects) < 2 {
		t.Fatalf("the fixture has %d roots and %d objects, the cases need two of each", len(base.Roots), len(base.Objects))
	}
	clone := func() celldelivery.Snapshot {
		b, err := celldelivery.EncodeSnapshot(base)
		if err != nil {
			t.Fatal(err)
		}
		s, err := celldelivery.ParseSnapshot(b)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Each case names the rule it breaks by the refusal it expects: a case that broke a
	// second rule would be refused for that one, and fail.
	type breaking struct {
		mutate func(*celldelivery.Snapshot)
		want   string
	}
	label := func(s *celldelivery.Snapshot, key string) {
		u := unstructured.Unstructured{Object: s.Objects[0].Manifest}
		labels := u.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[key] = "0c000000-0000-4000-8000-000000000001"
		u.SetLabels(labels)
	}
	number := func(s *celldelivery.Snapshot, n string) {
		s.Objects[0].Manifest["metadata"].(map[string]any)["generation"] = json.Number(n)
	}
	cases := map[string]breaking{
		"roots null":                {func(s *celldelivery.Snapshot) { s.Roots = nil }, "roots must be a list"},
		"unknown unit":              {func(s *celldelivery.Snapshot) { s.Roots[0].Unit = "service" }, "is not one of"},
		"content not a digest":      {func(s *celldelivery.Snapshot) { s.Roots[0].Content = "sha256:abc" }, "not a hex SHA-256"},
		"root name not a label":     {func(s *celldelivery.Snapshot) { s.Roots[0].Name = "Shop_API" }, "not a DNS label"},
		"roots out of order":        {func(s *celldelivery.Snapshot) { s.Roots[0], s.Roots[1] = s.Roots[1], s.Roots[0] }, "roots are not sorted"},
		"root repeated":             {func(s *celldelivery.Snapshot) { s.Roots[1].Name = s.Roots[0].Name }, "repeats"},
		"refersTo null":             {func(s *celldelivery.Snapshot) { s.Roots[0].RefersTo = nil }, "sorted list without repeats"},
		"refersTo unknown root":     {func(s *celldelivery.Snapshot) { s.Roots[0].RefersTo = []string{"zz-missing"} }, "which the snapshot does not hold"},
		"refersTo out of order":     {func(s *celldelivery.Snapshot) { s.Roots[0].RefersTo = []string{s.Roots[1].Name, s.Roots[0].Name} }, "sorted list without repeats"},
		"refersTo itself":           {func(s *celldelivery.Snapshot) { s.Roots[0].RefersTo = []string{s.Roots[0].Name} }, "cycle"},
		"objects null":              {func(s *celldelivery.Snapshot) { s.Objects = nil }, "objects must be a list"},
		"object of an unknown root": {func(s *celldelivery.Snapshot) { s.Objects[len(s.Objects)-1].Root = "zz-missing" }, "names root"},
		"objects out of order":      {func(s *celldelivery.Snapshot) { s.Objects[0], s.Objects[1] = s.Objects[1], s.Objects[0] }, "objects are not sorted"},
		"object without a name":     {func(s *celldelivery.Snapshot) { delete(s.Objects[0].Manifest["metadata"].(map[string]any), "name") }, "no apiVersion, kind or name"},
		"object with an owner reference": {func(s *celldelivery.Snapshot) {
			u := unstructured.Unstructured{Object: s.Objects[0].Manifest}
			u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "u"}})
		}, "carries owner references"},
		"object with owner references that do not convert": {func(s *celldelivery.Snapshot) {
			s.Objects[0].Manifest["metadata"].(map[string]any)["ownerReferences"] = []any{
				map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "name": "x", "uid": "u"}, nil}
		}, "carries owner references"},
		"object with the tenant label":      {func(s *celldelivery.Snapshot) { label(s, celldelivery.TenantIDLabel) }, "carries label " + celldelivery.TenantIDLabel},
		"object with the project label":     {func(s *celldelivery.Snapshot) { label(s, celldelivery.ProjectIDLabel) }, "carries label " + celldelivery.ProjectIDLabel},
		"object with the environment label": {func(s *celldelivery.Snapshot) { label(s, celldelivery.EnvironmentUIDLabel) }, "carries label " + celldelivery.EnvironmentUIDLabel},
		"negative zero":                     {func(s *celldelivery.Snapshot) { number(s, "-0") }, "holds the number -0"},
		"a fraction":                        {func(s *celldelivery.Snapshot) { number(s, "1.0") }, "holds the number 1.0"},
		"an exponent":                       {func(s *celldelivery.Snapshot) { number(s, "1e3") }, "holds the number 1e3"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := clone()
			c.mutate(&s)
			b, err := celldelivery.EncodeSnapshot(s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want ErrSnapshotInvalid for %q", err, c.want)
			}
		})
	}
	t.Run("one object under two roots", func(t *testing.T) {
		s := clone()
		dup := s.Objects[len(s.Objects)-1]
		copied := map[string]any{}
		for k, v := range dup.Manifest {
			copied[k] = v
		}
		// The same object again, under the root that sorts last: the objects stay sorted, and
		// only the identity repeats. A kind is held at the one version the type matrix pins,
		// so the same object under another version is refused for that version.
		s.Objects = append(s.Objects, celldelivery.SnapshotObject{Root: "zz-last", Manifest: copied})
		// A component root: it has no fields or references of its own to check.
		s.Roots = append(s.Roots, celldelivery.SnapshotRoot{Name: "zz-last", Unit: loopruntimev1.OwnershipUnitComponent, Content: s.Roots[0].Content, RefersTo: []string{}})
		b, err := celldelivery.EncodeSnapshot(s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), "twice") {
			t.Fatalf("%v, want ErrSnapshotInvalid for an object held twice", err)
		}
	})
	t.Run("a cycle of references", func(t *testing.T) {
		s := clone()
		s.Roots[0].RefersTo = []string{s.Roots[1].Name}
		s.Roots[1].RefersTo = []string{s.Roots[0].Name}
		b, err := celldelivery.EncodeSnapshot(s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("%v, want ErrSnapshotInvalid for a cycle", err)
		}
	})
	t.Run("an unknown field", func(t *testing.T) {
		b := bytes.Replace(oneFixture(t), []byte(`"roots":[{"name"`), []byte(`"roots":[{"weight":1,"name"`), 1)
		if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotInvalid) {
			t.Fatalf("%v, want ErrSnapshotInvalid", err)
		}
	})
	t.Run("over the size bound", func(t *testing.T) {
		b := append(oneFixture(t), bytes.Repeat([]byte(" "), celldelivery.MaxCanonicalSnapshotBytes)...)
		if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), "at most") {
			t.Fatalf("%v, want ErrSnapshotInvalid for the size", err)
		}
	})
}

// The same content in other bytes has another digest, so the cell takes only the canonical
// encoding: indented, or with the keys of a manifest in another order, it is refused.
func TestSnapshotNotCanonicallyEncodedIsRefused(t *testing.T) {
	raw := oneFixture(t)
	var indented bytes.Buffer
	if err := json.Indent(&indented, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	swapped := swapFirstManifestKeys(t, raw)
	for name, b := range map[string][]byte{"indented": indented.Bytes(), "keys out of order": swapped} {
		if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotNotCanonical) {
			t.Errorf("%s: %v, want ErrSnapshotNotCanonical", name, err)
		}
	}
}

// swapFirstManifestKeys moves the apiVersion of the first manifest after its kind.
func swapFirstManifestKeys(t *testing.T, raw []byte) []byte {
	t.Helper()
	i := bytes.Index(raw, []byte(`"manifest":{"apiVersion":`))
	if i < 0 {
		t.Fatal("the fixture's first manifest does not start with apiVersion")
	}
	start := i + len(`"manifest":{`)
	end := bytes.Index(raw[start:], []byte(`,"kind":`)) + start
	kindEnd := bytes.IndexAny(raw[end+len(`,"kind":"`):], `"`) + end + len(`,"kind":"`) + 1
	apiVersion := raw[start:end]
	kind := raw[end+1 : kindEnd]
	out := append([]byte{}, raw[:start]...)
	out = append(out, kind...)
	out = append(out, ',')
	out = append(out, apiVersion...)
	return append(out, raw[kindEnd:]...)
}

// An object hangs from its root from its first write: the root replaces any owner it named and
// is its only owner, as its
// controller, and its deletion waits for the object. A root not created yet has no UID, and
// a root of another namespace cannot own it.
func TestObjectHangsFromItsRoot(t *testing.T) {
	root := &loopruntimev1.OwnershipRoot{ObjectMeta: metav1.ObjectMeta{Name: "shop-api-workload-r1", Namespace: "app", UID: "root-uid"}}
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "shop-api", "namespace": "app",
			"ownerReferences": []any{map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "name": "earlier", "uid": "earlier-uid"}}}}}
	if err := celldelivery.OwnedBy(obj, root); err != nil {
		t.Fatal(err)
	}
	refs := obj.GetOwnerReferences()
	if len(refs) != 1 || refs[0].UID != "root-uid" || refs[0].Name != root.Name || refs[0].Kind != "OwnershipRoot" ||
		refs[0].APIVersion != "runtime.getloopscale.com/v1" || refs[0].Controller == nil || !*refs[0].Controller ||
		refs[0].BlockOwnerDeletion == nil || !*refs[0].BlockOwnerDeletion {
		t.Fatalf("owner references %+v, want the root alone, as controller, blocking its deletion", refs)
	}
	uncreated := root.DeepCopy()
	uncreated.UID = ""
	if err := celldelivery.OwnedBy(obj.DeepCopy(), uncreated); !errors.Is(err, celldelivery.ErrNoRoot) {
		t.Fatalf("root without a UID: %v, want ErrNoRoot", err)
	}
	elsewhere := root.DeepCopy()
	elsewhere.Namespace = "other"
	if err := celldelivery.OwnedBy(obj.DeepCopy(), elsewhere); !errors.Is(err, celldelivery.ErrForeignNamespace) {
		t.Fatalf("root of another namespace: %v, want ErrForeignNamespace", err)
	}
}

// A pass holds one parsed snapshot: its canonical bytes and what parsing them allocates. At
// the largest canonical snapshot the cell takes, that stays within the memory a pass may take
// (cellapi.MaxDecodedSnapshotBytes, which this measure derives). The measure counts every
// byte parsing allocates, transient ones included, so it is above what the pass holds.
func TestAParsedSnapshotStaysWithinTheOperatorsMemoryBudget(t *testing.T) {
	worst := 0.0
	for name, raw := range fixtures(t) {
		const runs = 10
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		for range runs {
			if _, err := celldelivery.ParseSnapshot(raw); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		runtime.ReadMemStats(&after)
		perByte := float64(after.TotalAlloc-before.TotalAlloc) / runs / float64(len(raw))
		t.Logf("%s: %d canonical bytes, %.1f bytes allocated per byte parsed", name, len(raw), perByte)
		worst = max(worst, perByte)
	}
	held := float64(cellapi.MaxDecodedSnapshotBytes) * (1 + worst)
	if held > cellapi.SnapshotMemoryBudget {
		t.Fatalf("a snapshot of %d canonical bytes takes %.0f bytes to parse, above the budget of %d", cellapi.MaxDecodedSnapshotBytes, held, cellapi.SnapshotMemoryBudget)
	}
}

// The stable route of a component with no confirmed instance leads to the candidate's
// Service before the core activates it, so only the candidate's ready pods may take its
// traffic (StableRouteServesActivated, formal/delivery/FirstRoute.tla): a Service that would
// publish the addresses of pods that are not ready is refused.
func TestASnapshotWhoseServicePublishesPodsThatAreNotReadyIsRefused(t *testing.T) {
	checked := 0
	for name, raw := range fixtures(t) {
		s, err := celldelivery.ParseSnapshot(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for i, o := range s.Objects {
			if o.Manifest["kind"] != "Service" {
				continue
			}
			for _, publish := range []bool{true, false} {
				b, err := celldelivery.EncodeSnapshot(s)
				if err != nil {
					t.Fatal(err)
				}
				changed, err := celldelivery.ParseSnapshot(b)
				if err != nil {
					t.Fatal(err)
				}
				changed.Objects[i].Manifest["spec"].(map[string]any)["publishNotReadyAddresses"] = publish
				if b, err = celldelivery.EncodeSnapshot(changed); err != nil {
					t.Fatal(err)
				}
				_, err = celldelivery.ParseSnapshot(b)
				switch {
				case publish && (!errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), "publishes the addresses of pods that are not ready")):
					t.Errorf("%s: Service %d with publishNotReadyAddresses: %v, want it refused", name, i, err)
				case !publish && err != nil:
					t.Errorf("%s: Service %d with publishNotReadyAddresses false: %v, want it read", name, i, err)
				}
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no fixture holds a Service")
	}
}

// The revision that removes an environment's last app holds nothing: no root and no object.
// The cell reads it as a revision like any other; only the core decides whether such a
// revision may be activated (delivery_decide activates one only for remove_app).
func TestAnEmptySnapshotIsARevision(t *testing.T) {
	b, err := celldelivery.EncodeSnapshot(celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots:         []celldelivery.SnapshotRoot{}, Objects: []celldelivery.SnapshotObject{},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := celldelivery.ParseSnapshot(b)
	if err != nil {
		t.Fatalf("an empty snapshot %s: %v", b, err)
	}
	if len(s.Roots) != 0 || len(s.Objects) != 0 {
		t.Fatalf("an empty snapshot read back %d roots and %d objects", len(s.Roots), len(s.Objects))
	}
}
