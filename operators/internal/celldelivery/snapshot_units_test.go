// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// parsedFixture is the shared fixture name, as the cell reads it.
func parsedFixture(t *testing.T, name string) celldelivery.Snapshot {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(snapshotDir, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := celldelivery.ParseSnapshot(raw)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

func rootOf(t *testing.T, s *celldelivery.Snapshot, name string) *celldelivery.SnapshotRoot {
	t.Helper()
	for i := range s.Roots {
		if s.Roots[i].Name == name {
			return &s.Roots[i]
		}
	}
	t.Fatalf("no root %s", name)
	return nil
}

func count(n int64) *int64 { return &n }

func manifestOf(t *testing.T, s *celldelivery.Snapshot, kind, name string) map[string]any {
	t.Helper()
	for _, o := range s.Objects {
		if o.Manifest["kind"] == kind && o.Manifest["metadata"].(map[string]any)["name"] == name {
			return o.Manifest
		}
	}
	t.Fatalf("no %s %s", kind, name)
	return nil
}

func removeObject(t *testing.T, s *celldelivery.Snapshot, kind, name string) {
	t.Helper()
	for i, o := range s.Objects {
		if o.Manifest["kind"] == kind && o.Manifest["metadata"].(map[string]any)["name"] == name {
			s.Objects = append(s.Objects[:i], s.Objects[i+1:]...)
			return
		}
	}
	t.Fatalf("no %s %s", kind, name)
}

// addCopy adds a copy of an object under another name, which sorts right after it.
func addCopy(t *testing.T, s *celldelivery.Snapshot, kind, name, copyName string) {
	t.Helper()
	for i, o := range s.Objects {
		if o.Manifest["kind"] == kind && o.Manifest["metadata"].(map[string]any)["name"] == name {
			raw, err := json.Marshal(o.Manifest)
			if err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var m map[string]any
			if err := dec.Decode(&m); err != nil {
				t.Fatal(err)
			}
			m["metadata"].(map[string]any)["name"] = copyName
			s.Objects = append(s.Objects[:i+1], append([]celldelivery.SnapshotObject{{Root: o.Root, Manifest: m}}, s.Objects[i+1:]...)...)
			return
		}
	}
	t.Fatalf("no %s %s", kind, name)
}

// The renderer's canary is read as the operator runs it: the workload says it is progressive,
// with its role and floor, and the canary that promotes it carries its steps.
func TestCanaryFixtureDeclaresWhatTheOperatorRuns(t *testing.T) {
	s := parsedFixture(t, "canary-autoscaled")
	w := rootOf(t, &s, "shop-api-workload")
	if w.Role != celldelivery.RoleServer || w.MinReplicas == nil || *w.MinReplicas != 2 || w.Delivery != celldelivery.DeliveryProgressive || w.DirectReason != "" {
		t.Fatalf("workload %+v", *w)
	}
	c := rootOf(t, &s, "shop-api-canary")
	if c.Unit != loopruntimev1.OwnershipUnitCanary || len(c.Steps) != 4 || c.Steps[0] != 0 || c.Steps[3] != 100 {
		t.Fatalf("canary %+v", *c)
	}
	zero := parsedFixture(t, "canary-scale-to-zero")
	if w := rootOf(t, &zero, "shop-api-workload"); w.Delivery != celldelivery.DeliveryDirect || w.DirectReason != celldelivery.DirectScaleToZero || *w.MinReplicas != 0 {
		t.Fatalf("a server at zero in a progressive environment: %+v", *w)
	}
}

// pauseAll pauses every workload of s as the API renders a paused revision: delivered
// directly because of the pause, its canonical ScaledObject at the paused count of zero,
// its floor kept.
func pauseAll(t *testing.T, s *celldelivery.Snapshot) {
	t.Helper()
	for i := range s.Roots {
		if s.Roots[i].Unit == "workload" {
			s.Roots[i].Delivery, s.Roots[i].DirectReason = celldelivery.DeliveryDirect, celldelivery.DirectPaused
		}
	}
	for _, o := range s.Objects {
		if o.Manifest["kind"] != "ScaledObject" {
			continue
		}
		meta := o.Manifest["metadata"].(map[string]any)
		annotations, _ := meta["annotations"].(map[string]any)
		if annotations == nil {
			annotations = map[string]any{}
		}
		annotations[cellapi.PausedReplicasAnnotation] = cellapi.PausedReplicas
		meta["annotations"] = annotations
	}
}

// A paused revision delivers every workload directly because of the pause, servers with a
// floor, servers at zero and workers alike, each at the floor it resumes to: the snapshot is
// read as it is.
func TestAPausedEnvironmentDeliversEveryWorkloadDirectly(t *testing.T) {
	s := parsedFixture(t, "cell-level-mixed")
	pauseAll(t, &s)
	b, err := celldelivery.EncodeSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := celldelivery.ParseSnapshot(b)
	if err != nil {
		t.Fatalf("a paused environment: %v", err)
	}
	floors := map[string]int64{}
	for _, r := range parsed.Roots {
		if r.Unit == "workload" {
			if r.DirectReason != celldelivery.DirectPaused {
				t.Fatalf("workload %s is delivered because of %q", r.Name, r.DirectReason)
			}
			floors[r.Name] = *r.MinReplicas
		}
	}
	if floors["shop-api-workload"] != 2 || floors["shop-jobs-workload"] != 1 || floors["shop-web-workload"] != 0 {
		t.Fatalf("the paused floors are %v, want the ones each workload resumes to", floors)
	}
}

// Each rule of the units' fields refuses a snapshot that breaks it, and only that rule: every
// case starts from a valid fixture.
func TestSnapshotUnitFieldsAreChecked(t *testing.T) {
	cases := map[string]struct {
		fixture string
		mutate  func(t *testing.T, s *celldelivery.Snapshot)
		want    string
	}{
		"role on a component": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) { rootOf(t, s, "shop-api").Role = "server" }, "carries the role, floor or delivery"},
		"floor on routes": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-routes").MinReplicas = count(1)
		}, "carries the role, floor or delivery"},
		"steps on a workload": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").Steps = []int64{0, 100}
		}, "carries the steps"},
		"workload without a role": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) { rootOf(t, s, "shop-api-workload").Role = "" }, "role \"\" is not"},
		"workload of another role": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").Role = "sidecar"
		}, "role \"sidecar\" is not"},
		"workload without a floor": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").MinReplicas = nil
		}, "minReplicas must be a count"},
		"negative floor": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").MinReplicas = count(-1)
		}, "minReplicas must be a count"},
		"direct without a reason": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = ""
		}, "directReason \"\" is not"},
		"no canary beside canaries": {"canary-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-jobs-workload").DirectReason = celldelivery.DirectEnvironment
		}, "because its environment runs no canary"},
		"a canary that leaves a domain out": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-canary").RefersTo = []string{"shop-api-routes"}
		}, "their domains are [cd-api-example-org shop-api-routes]"},
		"a canary of a domain of other routes": {"canary-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			// cd-api-example-org moves to the web's routes; the api's canary still weighs it.
			rootOf(t, s, "cd-api-example-org").RefersTo = []string{"shop-web-routes"}
		}, "their domains are [shop-api-routes]"},
		"a canary of routes of two workloads": {"canary-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-routes").RefersTo = []string{"shop-api-workload", "shop-web-workload"}
		}, "not to one workload"},
		"a workload without a Deployment": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			removeObject(t, s, "Deployment", "shop-api")
		}, "holds 0 Deployments and 1 ScaledObjects"},
		"a workload of two Deployments": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			addCopy(t, s, "Deployment", "shop-api", "shop-api-z")
		}, "holds 2 Deployments"},
		"a workload of two ScaledObjects": {"direct-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			addCopy(t, s, "ScaledObject", "shop-api-scaledobject", "shop-api-scaledobject-z")
		}, "and 2 ScaledObjects"},
		"a ScaledObject of another Deployment": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			manifestOf(t, s, "ScaledObject", "shop-api-scaledobject")["spec"].(map[string]any)["scaleTargetRef"].(map[string]any)["name"] = "shop-web"
		}, "not Deployment shop-api"},
		"a canary that leaves a domain's route unweighed": {"canary-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			removeObject(t, s, "IngressRoute", "cd-api-example-org-canary")
		}, "weighs the routes"},
		"a weighted route to a Service": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			// Every weighted route goes to a Service of the canary's name, so only the kind is wrong.
			for _, name := range []string{"shop-api-canary", "cd-api-example-org-canary"} {
				route := manifestOf(t, s, "IngressRoute", name)["spec"].(map[string]any)["routes"].([]any)[0].(map[string]any)
				route["services"] = []any{map[string]any{"name": "shop-api-canary", "port": json.Number("8080")}}
			}
		}, "not to the canary's TraefikService"},
		"weighted routes to two TraefikServices": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			route := manifestOf(t, s, "IngressRoute", "cd-api-example-org-canary")["spec"].(map[string]any)["routes"].([]any)[0].(map[string]any)
			route["services"] = []any{map[string]any{"kind": "TraefikService", "name": "other"}}
		}, "not to the canary's TraefikService"},
		"a canary that holds a Service": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			moved := celldelivery.SnapshotObject{Root: "shop-api-canary", Manifest: manifestOf(t, s, "Service", "shop-api")}
			removeObject(t, s, "Service", "shop-api")
			// The objects stay sorted: a v1 Service sorts after the canary's other objects.
			last := -1
			for i, o := range s.Objects {
				if o.Root == "shop-api-canary" {
					last = i
				}
			}
			s.Objects = append(s.Objects[:last+1], append([]celldelivery.SnapshotObject{moved}, s.Objects[last+1:]...)...)
		}, "a canary holds weighted IngressRoutes"},
		"routes of no workload before their canary": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-routes").RefersTo = []string{}
		}, "not to one workload"},
		"a second routes of a canary's workload": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			root := *rootOf(t, s, "shop-api-routes")
			root.Name = "zz-routes"
			s.Roots = append(s.Roots, root)
			addCopy(t, s, "IngressRoute", "shop-api", "extra")
			for i, o := range s.Objects {
				if o.Manifest["metadata"].(map[string]any)["name"] == "extra" {
					o.Root = "zz-routes"
					s.Objects = append(append(s.Objects[:i:i], s.Objects[i+1:]...), o)
					break
				}
			}
		}, "both route workload shop-api-workload"},
		"a weighted route behind the stable one": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			route := manifestOf(t, s, "IngressRoute", "shop-api-canary")["spec"].(map[string]any)["routes"].([]any)[0].(map[string]any)
			route["priority"] = json.Number("10")
		}, "does not come before a stable route"},
		"a weighted route on fewer entry points": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			manifestOf(t, s, "IngressRoute", "shop-api-canary")["spec"].(map[string]any)["entryPoints"] = []any{"web"}
		}, "weighs the routes"},
		"routes without rules": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			for _, o := range s.Objects {
				if o.Manifest["kind"] == "IngressRoute" {
					o.Manifest["spec"].(map[string]any)["routes"] = []any{}
				}
			}
		}, "weighs no route"},
		"two AnalysisTemplates": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			addCopy(t, s, "AnalysisTemplate", "shop-api-canary", "shop-api-canary2")
		}, "holds two AnalysisTemplates"},
		"a ScaledObject target that is not a string": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			manifestOf(t, s, "ScaledObject", "shop-api-scaledobject")["spec"].(map[string]any)["scaleTargetRef"].(map[string]any)["apiVersion"] = json.Number("42")
		}, "scaleTargetRef.apiVersion"},
		"a ScaledObject of another API": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			manifestOf(t, s, "ScaledObject", "shop-api-scaledobject")["spec"].(map[string]any)["scaleTargetRef"].(map[string]any)["apiVersion"] = "other.example/v1"
		}, "not Deployment shop-api"},
		"a ScaledObject of another name": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			manifestOf(t, s, "ScaledObject", "shop-api-scaledobject")["metadata"].(map[string]any)["name"] = "shop-api-scaledobject2"
		}, "the name the scale admission takes"},
		"routes of no workload": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-routes").RefersTo = []string{}
		}, "not to one workload"},
		"routes of two workloads without a canary": {"canary-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-web-routes").RefersTo = []string{"shop-api-workload", "shop-web-workload"}
		}, "not to one workload"},
		"a domain of no routes": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "cd-api-example-org").RefersTo = []string{}
		}, "not to one routes"},
		"workload without a delivery": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").Delivery = ""
		}, "delivery \"\" is not"},
		"unknown direct reason": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = "suspended"
		}, "directReason \"suspended\" is not"},
		"a paused workload beside a canary": {"canary-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			pauseAll(t, s)
		}, "which is not progressive"},
		"a paused workload beside one that runs": {"cell-level-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			pauseAll(t, s)
			rootOf(t, s, "shop-jobs-workload").DirectReason = celldelivery.DirectWorker
		}, "is not paused"},
		"a paused workload whose ScaledObject runs": {"direct-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectPaused
		}, "is paused: false, and the workload is delivered as paused: true"},
		"a paused ScaledObject in a revision that runs": {"direct-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			pauseAll(t, s)
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectEnvironment
		}, "is paused: true, and the workload is delivered as paused: false"},
		"a paused workload with no ScaledObject": {"direct-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			// The Deployment holds the floor itself, as it would without the scale chain.
			kept := s.Objects[:0]
			for _, o := range s.Objects {
				switch o.Manifest["kind"] {
				case "ScaledObject":
					continue
				case "Deployment":
					if err := unstructured.SetNestedField(o.Manifest, int64(2), "spec", "replicas"); err != nil {
						t.Fatal(err)
					}
				}
				kept = append(kept, o)
			}
			s.Objects = kept
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectPaused
		}, "no ScaledObject holds its Deployment at zero"},
		"scale to zero with a floor": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectScaleToZero
		}, "delivered directly to scale to zero"},
		"a server delivered as a worker": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectWorker
		}, "delivered directly as a worker"},
		"a worker delivered because of the cell": {"worker-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-jobs-workload").DirectReason = celldelivery.DirectCellLevel
		}, "delivered directly because of the cell, as a worker"},
		"a server at zero delivered because of the cell": {"direct-scale-to-zero", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectCellLevel
		}, "delivered directly because of the cell, as a server with a floor of 0"},
		"a cell that runs no canary beside a canary": {"canary-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			w := rootOf(t, s, "shop-jobs-workload")
			w.Role, w.DirectReason = celldelivery.RoleServer, celldelivery.DirectCellLevel
		}, "because its cell runs no canary, and the snapshot holds a canary"},
		"the cell beside the environment": {"cell-level-mixed", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-jobs-workload").DirectReason = celldelivery.DirectEnvironment
		}, "because its environment runs no canary"},
		"progressive without a canary": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			w := rootOf(t, s, "shop-api-workload")
			w.Delivery, w.DirectReason = celldelivery.DeliveryProgressive, ""
		}, "no canary promotes it"},
		"progressive worker": {"worker-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			w := rootOf(t, s, "shop-jobs-workload")
			w.Delivery, w.DirectReason = celldelivery.DeliveryProgressive, ""
		}, "a canary needs a server"},
		"progressive at zero": {"direct-scale-to-zero", func(t *testing.T, s *celldelivery.Snapshot) {
			w := rootOf(t, s, "shop-api-workload")
			w.Delivery, w.DirectReason = celldelivery.DeliveryProgressive, ""
		}, "a canary needs a server"},
		"progressive with a direct reason": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectScaleToZero
		}, "a progressive delivery with directReason"},
		"canary without steps": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) { rootOf(t, s, "shop-api-canary").Steps = nil }, "must go from 0 to 100"},
		"steps that do not start at 0": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-canary").Steps = []int64{20, 50, 100}
		}, "must go from 0 to 100"},
		"steps that do not end at 100": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-canary").Steps = []int64{0, 20, 50}
		}, "must go from 0 to 100"},
		"one step": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) { rootOf(t, s, "shop-api-canary").Steps = []int64{100} }, "must go from 0 to 100"},
		"a step repeated": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-canary").Steps = []int64{0, 50, 50, 100}
		}, "strictly ascending"},
		"a step back": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-canary").Steps = []int64{0, 50, 20, 100}
		}, "strictly ascending"},
		"canary without routes": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-canary").RefersTo = []string{"cd-api-example-org"}
		}, "refers to no routes"},
		"canary of a component": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-canary").RefersTo = []string{"cd-api-example-org", "shop-api", "shop-api-routes"}
		}, "a canary weighs routes and domains"},
		"canary of a direct workload": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").Delivery = celldelivery.DeliveryDirect
		}, "which is not progressive"},
		"two canaries of one workload": {"canary-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			second := *rootOf(t, s, "shop-api-canary")
			second.Name = "shop-api-canary2"
			for i := range s.Roots {
				if s.Roots[i].Name == "shop-api-routes" {
					s.Roots = append(s.Roots[:i], append([]celldelivery.SnapshotRoot{second}, s.Roots[i:]...)...)
					return
				}
			}
		}, "promoted by two canaries"},
		"a floor the Deployment does not hold": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").MinReplicas = count(3)
		}, "declares a floor of 3, its objects hold 2"},
		"a floor the ScaledObject does not hold": {"direct-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").MinReplicas = count(1)
		}, "declares a floor of 1, its objects hold 2"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := parsedFixture(t, c.fixture)
			c.mutate(t, &s)
			b, err := celldelivery.EncodeSnapshot(s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := celldelivery.ParseSnapshot(b); !errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want ErrSnapshotInvalid for %q", err, c.want)
			}
		})
	}
}

// A workload that scales is held to its ScaledObject's floor, not to the replicas its
// Deployment starts with.
func TestWorkloadFloorIsTheScaledObjects(t *testing.T) {
	s := parsedFixture(t, "direct-autoscaled")
	for _, o := range s.Objects {
		if o.Manifest["kind"] == "ScaledObject" {
			o.Manifest["spec"].(map[string]any)["minReplicaCount"] = json.Number("3")
		}
	}
	rootOf(t, &s, "shop-api-workload").MinReplicas = count(3)
	b, err := celldelivery.EncodeSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := celldelivery.ParseSnapshot(b); err != nil {
		t.Fatalf("a floor of 3 under a ScaledObject of minimum 3 and a Deployment of 2 replicas: %v", err)
	}
}

// The level a snapshot requires is read from its units alone, as the API reads it
// (manifests.SnapshotOperatorLevel): a canary requires CanaryOperatorLevel, and the
// fixture of a cell that runs no canary requires none above the operator's.
func TestTheLevelASnapshotRequires(t *testing.T) {
	for name, want := range map[string]int{
		"canary-manual": 2, "canary-autoscaled": 2, "canary-mixed": 2,
		"canary-scale-to-zero": 1, "direct-manual": 1, "worker-autoscaled": 1, "cell-level-mixed": 1,
	} {
		raw, err := os.ReadFile(filepath.Join(snapshotDir, name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := celldelivery.RequiredOperatorLevel(raw); err != nil || got != want {
			t.Errorf("%s requires level %d (%v), want %d", name, got, err, want)
		}
	}
	if _, err := celldelivery.RequiredOperatorLevel([]byte("probe")); !errors.Is(err, celldelivery.ErrSnapshotInvalid) {
		t.Errorf("bytes that are no snapshot: %v, want ErrSnapshotInvalid", err)
	}
}
