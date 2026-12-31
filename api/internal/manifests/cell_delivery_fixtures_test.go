// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var updateCellDeliveryFixtures = flag.Bool("update-cell-delivery-fixtures", false,
	"rewrite testdata/cell-delivery from the renderer")

// cellDeliveryDir holds what the renderer emits for each delivery and scaling
// modality of the type matrix. The operators module reads these files to prove,
// against a real API server, that the cell admits the renderer's output once the
// operator prepares it (operators/internal/deliveryadmission).
const cellDeliveryDir = "testdata/cell-delivery"

const fixtureDigest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// cellDeliveryModalities are the renders the fixtures hold, one per modality
// combination the matrix names: direct and canary delivery, each with manual,
// autoscaled and scale-to-zero scaling (a canary that scales to zero hands its
// HPA from the Rollout to KEDA), a worker, and a fixed app on the permanent scale
// chain, running and paused.
func cellDeliveryModalities() map[string]RenderInput {
	server := func(scaling *AutoscalingConfig) []AppManifestInput {
		return []AppManifestInput{{
			Name: "api", Type: ServiceTypeServer, Port: 8080, ImageRef: "registry.example/api" + fixtureDigest,
			Autoscaling: scaling, Secrets: []string{"DATABASE_URL"},
			CustomDomains: []CustomDomainInput{{Domain: "api.example.org", ID: "d1"}},
		}}
	}
	worker := []AppManifestInput{{
		Name: "jobs", Type: ServiceTypeWorker, ImageRef: "registry.example/jobs" + fixtureDigest,
		Autoscaling: &AutoscalingConfig{MinReplicas: 1, MaxReplicas: 4, TargetCPU: 70},
	}}
	input := func(env string, progressive bool, apps []AppManifestInput) RenderInput {
		in := RenderInput{
			TenantID: "tenant-a", ProjectID: "shop", Environment: env,
			BuildID: "build-1", ReleaseID: "release-1", BaseDomain: "apps.example.com",
			ClusterIssuerName: "letsencrypt", Plan: "pro", AppRequestBodyLimit: 32 << 20,
			ProgressiveDelivery: progressive, Apps: apps,
		}
		if progressive {
			// A progressive render is for a cell whose operator runs the canary.
			in.PrometheusAddress = "http://prometheus.monitoring:9090"
			in.CellOperatorLevel = CanaryOperatorLevel
		}
		return in
	}
	hpa := &AutoscalingConfig{MinReplicas: 2, MaxReplicas: 5, TargetCPU: 70, TargetMemory: 80}
	// The operator's snapshot scales every app by its canonical ScaledObject and holds the
	// paused Service (RenderSnapshot); direct-paused is the same environment paused.
	chained := input("direct-chain", false, server(nil))
	chained.PermanentScaleChain = true
	paused := input("direct-paused", false, server(nil))
	paused.PermanentScaleChain, paused.Paused = true, true
	return map[string]RenderInput{
		"direct-chain":         chained,
		"direct-paused":        paused,
		"direct-manual":        input("direct-manual", false, server(nil)),
		"direct-autoscaled":    input("direct-auto", false, server(hpa)),
		"direct-scale-to-zero": input("direct-zero", false, server(&AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3})),
		"canary-manual":        input("canary-manual", true, server(nil)),
		"canary-autoscaled":    input("canary-auto", true, server(hpa)),
		"canary-scale-to-zero": input("canary-zero", true, server(&AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3})),
		"worker-autoscaled":    input("worker-auto", false, worker),
	}
}

// The fixtures are exactly what the renderer emits today. A renderer change that
// alters them fails here until the fixtures are rewritten with
// -update-cell-delivery-fixtures, and the operators' admission test then checks
// the new output against the cell's policies.
func TestCellDeliveryFixturesMatchTheRenderer(t *testing.T) {
	modalities := cellDeliveryModalities()
	for name, input := range modalities {
		docs, err := RenderDocs(input)
		if err != nil {
			t.Fatalf("%s: render: %v", name, err)
		}
		rendered := Concat(docs) + "\n"
		path := filepath.Join(cellDeliveryDir, name+".yaml")
		if *updateCellDeliveryFixtures {
			if err := os.MkdirAll(cellDeliveryDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(rendered), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		stored, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v (rewrite with go test -run %s -update-cell-delivery-fixtures)", name, err, t.Name())
		}
		if string(stored) != rendered {
			t.Errorf("%s: %s is not what the renderer emits; rewrite it with go test -run %s -update-cell-delivery-fixtures", name, path, t.Name())
		}
	}
	entries, err := os.ReadDir(cellDeliveryDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, ok := modalities[strings.TrimSuffix(e.Name(), ".yaml")]; !ok {
			t.Errorf("%s/%s matches no modality; remove it", cellDeliveryDir, e.Name())
		}
	}
}
