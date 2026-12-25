// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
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
		"workload without a delivery": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").Delivery = ""
		}, "delivery \"\" is not"},
		"unknown direct reason": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = "paused"
		}, "directReason \"paused\" is not"},
		"scale to zero with a floor": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectScaleToZero
		}, "delivered directly to scale to zero"},
		"a server delivered as a worker": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").DirectReason = celldelivery.DirectWorker
		}, "delivered directly as a worker"},
		"progressive without a canary": {"direct-manual", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").Delivery = celldelivery.DeliveryProgressive
		}, "no canary promotes it"},
		"progressive worker": {"worker-autoscaled", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-jobs-workload").Delivery = celldelivery.DeliveryProgressive
		}, "a canary needs a server"},
		"progressive at zero": {"direct-scale-to-zero", func(t *testing.T, s *celldelivery.Snapshot) {
			rootOf(t, s, "shop-api-workload").Delivery = celldelivery.DeliveryProgressive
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
