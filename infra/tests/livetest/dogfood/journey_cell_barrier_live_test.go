// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Cell barrier (#1296, #1538): the cells that deliver by operator serve and register the write
// barrier, whose registrations fail closed.
//
// For each cell of LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_CELLS (the cells that deliver by
// operator: the cell helmfile refuses an identity cell that does not) the journey checks that
// the barrier server runs three Ready pods on three nodes, that its disruption budget keeps two
// and counts every Ready pod healthy, and that the barrier decides: it creates a namespace
// marked as an environment's and checks that the namespace exclusion refuses a ConfigMap in it,
// as it refuses every CREATE there by anyone but the operator and the control plane. The
// probe namespace has no record in the barrier, so the control plane's own CREATEs in it
// (its default ServiceAccount) may be refused too until it is deleted. A refusal
// because the API server cannot call the webhook fails the journey. It logs the zones the pods
// run in; the zone spread is a preference of the chart, which a cell with fewer zones than pods
// cannot meet.
//
// It deletes the namespace it created and waits for it to go.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=cell-barrier
package dogfood

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// cellBarrierBudget is the journey's share of its group's recorded time
	// (staging-journey-durations.json): reads, one refused CREATE and a namespace deletion.
	cellBarrierBudget = 3 * time.Minute
	// barrierReplicas and barrierMinAvailable are the chart's (values.yaml, cellBarrier).
	barrierReplicas     = 3
	barrierMinAvailable = 2
	probeDeleteTimeout  = 2 * time.Minute
)

var _ = Describe("Cell barrier", Label("live", "dogfood", "cell-barrier"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		cells  []string
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), cellBarrierBudget)
		DeferCleanup(func() { cancel() })
		cells = strings.Fields(os.Getenv(CellIdentityCellsEnv))
		Expect(cells).ToNot(BeEmpty(), "set %s to the cells that deliver by operator", CellIdentityCellsEnv)
	})

	It("runs the barrier server on three nodes of each cell, under its disruption budget", func() {
		for _, cell := range cells {
			pods, err := BarrierPods(ctx, HostKubectl, cell)
			Expect(err).ToNot(HaveOccurred())
			Expect(CheckBarrierSpread(pods, barrierReplicas)).To(Succeed(), "%s: %+v", cell, pods)
			zones := map[string]bool{}
			for _, pod := range pods {
				zones[pod.Zone] = true
			}
			By(fmt.Sprintf("%s: %d barrier pods on %d nodes in %d zones", cell, len(pods), len(pods), len(zones)))

			kept, healthy, err := BarrierBudget(ctx, HostKubectl, cell)
			Expect(err).ToNot(HaveOccurred())
			Expect(kept).To(Equal(barrierMinAvailable), "%s: the barrier's disruption budget keeps %d pods", cell, kept)
			Expect(healthy).To(Equal(barrierReplicas), "%s: the barrier's disruption budget counts %d healthy pods", cell, healthy)
		}
	})

	It("refuses a CREATE in an environment's namespace by anyone but the operator", func() {
		for _, cell := range cells {
			namespace := fmt.Sprintf("barrier-probe-%d", time.Now().UnixNano())
			// The exclusion keeps the label as it was at the namespace's creation, so it goes on
			// with the namespace, as the operator creates an environment's.
			manifest := filepath.Join(GinkgoT().TempDir(), "namespace.yaml")
			Expect(os.WriteFile(manifest, []byte(fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n  labels:\n    %s: %s\n",
				namespace, BarrierEnvironmentLabel, namespace)), 0o600)).To(Succeed())
			_, err := HostKubectl(ctx, "--context", cell, "create", "-f", manifest)
			Expect(err).ToNot(HaveOccurred(), "%s: create the probe namespace %s", cell, namespace)
			DeferCleanup(func(ctx SpecContext) {
				_, err := HostKubectl(ctx, "--context", cell, "delete", "namespace", namespace, "--wait=false")
				Expect(err).ToNot(HaveOccurred(), "%s: delete the probe namespace %s", cell, namespace)
				Expect(WaitFor(ctx, cell+": the probe namespace "+namespace+" is gone", probeDeleteTimeout, 5*time.Second,
					func(ctx context.Context) (bool, string) {
						out, err := HostKubectl(ctx, "--context", cell, "get", "namespace", namespace, "--ignore-not-found", "-o", "name")
						if err != nil {
							return false, err.Error()
						}
						return out == "", "still there: " + out
					})).To(Succeed())
			}, NodeTimeout(probeDeleteTimeout+30*time.Second))
			_, err = HostKubectl(ctx, "--context", cell, "-n", namespace, "create", "configmap", "barrier-probe", "--from-literal=probe=1")
			Expect(CheckExclusionRefusal(err)).To(Succeed(), "%s: a ConfigMap in %s", cell, namespace)
			By(cell + ": the namespace exclusion refused a ConfigMap in " + namespace)
		}
	})
})
