// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Cell metrics — ADR-0008 Phase 0.
// Emitted by a periodic collector (query: SELECT cell_id, COUNT(*) FROM tenants GROUP BY cell_id).
var (
	// CellTenantCount tracks the number of tenants assigned to each Cell.
	// Used to monitor Cell capacity and trigger auto-provisioning in Phase 3.
	// Alert (Phase 3): LoopRuntimeCellCapacityWarning fires when > 500 tenants per Cell.
	CellTenantCount = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_cell_tenant_count",
		Help: "Number of tenants assigned to each Cell.",
	}, []string{"cell_id"})

	// CellDiscoveryCount tracks the number of cells currently discovered by DynamicRouter.
	// MEET-053 A-09: Feeds LoopRuntimeCellDiscoveryEmpty alert (critical when == 0 for 60s).
	CellDiscoveryCount = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_cell_discovery_count",
		Help: "Number of cells currently discovered by DynamicRouter.",
	})

	// OrphanedTenants tracks tenants assigned to cells that no longer exist in the router.
	// MEET-053 D-04: Non-zero value means tenants cannot deploy until cell is restored
	// or tenants are migrated.
	OrphanedTenants = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_orphaned_tenants",
		Help: "Number of tenants assigned to cells not currently discovered by the router.",
	})

	// CellRoutingDecisions tracks every decision made by DynamicRouter.Resolve()
	// labelled by cell + outcome. CHG-2026-04-30-INFRA-NORMALIZE / Phase 5
	// T5.4 (ADR D6 mandate: observability BEFORE feature ships) +
	// MEET-INFRA-NORMALIZE-T3-multi-cell condition C19 (cell-unavailable
	// handled deterministically, returns 503 not 500).
	//
	// Decision values:
	//   "assigned"   — cell found, request routed normally
	//   "fallback"   — primary cell unavailable, default-cell substituted
	//   "error"      — cell_id empty or unknown, no fallback possible
	CellRoutingDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_cell_routing_decisions_total",
		Help: "Routing decisions made by DynamicRouter, labelled by cell + outcome (assigned|fallback|error).",
	}, []string{"cell", "decision"})

	// EdgeRouteLookups counts the edge's host -> cell lookups by outcome
	// (routed|not_found|unavailable|unauthorized|bad_request). A rise in
	// "unavailable" means the edge is refusing live traffic.
	EdgeRouteLookups = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "loop_runtime_edge_route_lookups_total",
		Help: "Edge host-to-cell lookups served by /internal/edge/route, labelled by outcome.",
	}, []string{"outcome"})

	// ClusterCredentialStatus mirrors each ClusterCredential's status.connected, which the
	// platform operator sets from a request to the cell's /healthz. placement.K8sCellStore
	// writes it on every read of the cells. Alert: ClusterCredentialDisconnected.
	ClusterCredentialStatus = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_cluster_credential_status",
		Help: "1 if the cell's ClusterCredential reports status.connected=true, 0 otherwise.",
	}, []string{"cell"})

	// ClusterCredentialArgoCDServer is 1 for each cell whose ClusterCredential asks Argo CD
	// to manage it (spec.scope.argocd), labelled with the API server Argo CD knows it by.
	// An Argo CD application controller reports argocd_cluster_info only for the clusters
	// it owns, so a server here and absent there is a cell no controller reconciles (#1002).
	// Alert: ArgoCDClusterWithoutController.
	ClusterCredentialArgoCDServer = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_cluster_credential_argocd_server",
		Help: "1 for each cell Argo CD should manage, labelled with the cell's API server.",
	}, []string{"cell", "server"})

	// PulumiArchivesTotal tracks the number of Pulumi state archives
	// in s3://loop-runtime-archive/pulumi-state/. CHG-2026-04-30-INFRA-NORMALIZE
	// Phase 3 condition C20. Updated by the quarterly archive scan
	// (.github/workflows/pulumi-archive.yml). Alert
	// PulumiArchiveStaleness fires when no archive in 90d.
	PulumiArchivesTotal = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_pulumi_archives_total",
		Help: "Number of Pulumi state archives currently in S3 (loop-runtime-archive/pulumi-state/).",
	})

	// PulumiStacksTotal tracks the number of live Pulumi stacks across
	// the canonical project. C20 + monitors the re-introduction of a
	// parallel-project stack (any stack outside the canonical name set →
	// PulumiOrphanStackDetected alert).
	PulumiStacksTotal = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_pulumi_stacks_total",
		Help: "Number of live Pulumi stacks in the canonical project (loop-runtime-infra).",
	})
)

// Leader election metrics — MEET-2026-04-04-029 P1.
var (
	// LeaderStatus is 1 if this replica holds the leader advisory lock, 0 otherwise.
	// Alert: LoopRuntimeLeaderLost fires when all replicas report 0 for > 2 minutes.
	LeaderStatus = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "loop_runtime_api_leader_status",
		Help: "Whether this API replica holds the leader advisory lock (1=leader, 0=follower).",
	})
)

// PlacementDecisions counts the placement engine's decisions by the rule it
// followed: usage (most free CPU), tenant_count (no usage source) or
// tenant_count_fallback (a usage sample missing or stale). A rising fallback
// rate means placement is blind to load (getloopscale/loop-runtime#980).
var PlacementDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_placement_decisions_total",
	Help: "Tenant placement decisions, labelled by the rule followed (usage|tenant_count|tenant_count_fallback).",
}, []string{"rule"})

// PlacementCapacityRefusals counts the requests refused because the tenant's
// cell could not reach what they add (CELL_CAPACITY_EXHAUSTED, #1027), by what
// was refused: signup (no eligible cell can reach a new tenant's entry
// footprint), deploy or scale. Alert: LoopRuntimeCellCapacityRefusals.
var PlacementCapacityRefusals = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "loop_runtime_placement_capacity_refusals_total",
	Help: "Requests refused because the tenant's cell cannot reach the CPU or memory they add, labelled by reason (signup|deploy|scale).",
}, []string{"reason"})

// CellReachableCPU and CellReachableMemory are what each cell can still reach
// in its latest usage sample: allocatable plus NodePool headroom, less what
// scheduled and pending pods request. Every API replica exports the same
// sample, so read them with max by (cell). Reservations of the last minutes are
// not subtracted: they last until the next samples see their pods. Alert:
// LoopRuntimeCellHeadroomLow.
var (
	CellReachableCPU = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_cell_reachable_cpu_millicores",
		Help: "CPU, in millicores, the cell can still reach for new pods in its latest usage sample.",
	}, []string{"cell"})
	CellReachableMemory = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "loop_runtime_cell_reachable_memory_bytes",
		Help: "Memory, in bytes, the cell can still reach for new pods in its latest usage sample.",
	}, []string{"cell"})
)
