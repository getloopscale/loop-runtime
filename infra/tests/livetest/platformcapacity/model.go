// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

// Limit is one hard limit that bounds how many apps preprod holds, with where its value
// comes from. Label is Observed (the configured value, read in the source), Reported (a
// document or a comment says so; for AWS, its published quota) or Inferred (derived; Bound
// says how).
type Limit struct {
	Tier   string `json:"tier"`
	Limit  string `json:"limit"`
	Value  string `json:"value"`
	Bound  string `json:"apps_bound"`
	Source string `json:"source"`
	Label  string `json:"label"`
}

// CapacityModel is what the configuration predicts, written into every report next to
// what the run measured, so a run confirms or refutes it. Sources: getloopscale/loop-runtime
// (no prefix), getloopscale/infra-live (infra-live:), AWS documentation (aws:), as of
// 2026-12-19. A run's numbers win over this table.
func CapacityModel() []Limit {
	return []Limit{
		{"compute", "node groups", "fixed sizes, no Karpenter and no cluster autoscaler: core 2 x t3.xlarge, build 6 x 2 vCPU Spot, cell-0 and cell-1 3 x t3.large each, secrets 1 x t3.medium, a tainted sandbox node",
			"nodes never grow: the cells' room is the room for apps", "infra-live:preprod/us-east-1/preprod/env.hcl:78-117", "Observed"},
		{"compute", "app pods per cell", "35 (t3.large 1930m allocatable; platform pods 1555m on the first node; daemonsets 250m per node; an app pod 100m)",
			"about 35 apps with both cells, 17 when the API places every tenant on one cell", "infra-live:tests/preprod_cells_fit_validation_apps_test.sh:8-16", "Reported (measured 2026-12-19), bound Inferred"},
		{"compute", "default app", "2 replicas, 100m CPU and 128Mi requested each",
			"2 pods per app", "api/internal/manifests/renderer_rollout.go:532-547; operators/internal/constants/ports.go:70-71", "Observed"},
		{"compute", "pods per node", "t3.large 35, t3.xlarge 58, t3.medium 17: ENIs x (IPs per ENI - 1) + 2; no prefix delegation is set",
			"105 pod slots per cell, platform pods included; CPU binds first", "aws:eks best-practices custom-networking; no ENABLE_PREFIX_DELEGATION in infra-modules or infra-live", "Reported (AWS), absence Observed"},
		{"network", "pod IPs", "two private /20 subnets, about 4075 free addresses each, pods take node subnet addresses",
			"thousands of pods: not a bound at these node counts", "infra-modules networking/vpc/main.tf:4; infra-live:preprod/us-east-1/preprod/networking/vpc/terragrunt.hcl:21,36-38", "Inferred"},
		{"edge", "ALB rules and targets", "one ALB per cell, instance targets on Traefik's NodePort, one rule with no host",
			"an app adds no ALB rule and no target group: not a bound", "infra/helm/traefik/values-alb.yaml.gotmpl:3-5,45-62", "Observed"},
		{"edge", "CloudFront KeyValueStore", "one route:<label> key per app host and environment; 5 MB a store, 512 B a key, 1 KB a value, 50 keys per update",
			"tens of thousands of apps", "api/internal/placement/edge_kv_publisher.go:17; aws:cloudfront-limits.html#limits-kvs", "Observed (keys), Reported (quotas)"},
		{"edge", "Traefik rate limit", "100 requests a second, burst 200, per client and per Traefik pod (2 per cell); the client is the request's peer unless sourceCriterion says otherwise, and none is set",
			"if the peer is the ALB, all of a cell's app traffic shares it: the run's 429s at the edge say", "infra/helm/traefik/middlewares.yaml:26-33", "Observed (config), bound Inferred"},
		{"registry", "ECR repositories", "one per app, <prefix>/<tenant>/<project>-<app>; 100,000 per region; PutImage 10 a second",
			"100,000 apps per region", "infra/helmfile/environments/preprod.yaml:347-353; aws:ECR service-quotas.html", "Observed (layout), Reported (quotas)"},
		{"builds", "concurrent builds", "3 per tenant, 20 per cell; a build queued 5 minutes is reaped; admission control off",
			"deploy rate, not app count: a tenant deploying more than 3 apps at once loses builds after 5 minutes", "charts/loop-runtime-api/values.yaml:165-168; api/internal/config/config.go:622", "Observed"},
		{"builds", "build pool", "6 fixed Spot nodes of 2 vCPU; a build step's BuildKit asks 500m",
			"about 10 build steps at once: sets time to ACTIVE under a burst", "infra-live:preprod/us-east-1/preprod/env.hcl:79-93", "Observed (size), Reported (10 steps)"},
		{"control plane", "API", "1 replica; pgx pool of 25; writes refused above 90% of the pool",
			"deploy throughput, not app count", "infra/helmfile/environments/preprod.yaml:86-87; charts/loop-runtime-api/values.yaml:43", "Observed"},
		{"control plane", "platform database", "RDS db.t4g.medium, max_connections not set (the engine's default from instance memory)",
			"not a bound for 1 API replica", "infra-live:preprod/us-east-1/preprod/env.hcl:126", "Observed (class), default Inferred"},
		{"control plane", "API rate limit", "120 writes and 1000 reads a minute per tenant and user",
			"a tenant deploys at most about 40 apps a minute (3 writes each)", "api/cmd/main.go:251-255", "Observed"},
		{"control plane", "session exchange", "10 a minute per client address (loop-console)",
			"signing tenants up from one machine: 10 a minute", "getloopscale/loop-console internal/routes/session_token.go:31-32", "Observed"},
		{"gitops", "Gitea and Argo CD", "one GitOps repository per tenant on 1 Gitea replica with a 1Gi volume; one Argo CD Application per project environment, 3 controller shards",
			"no configured cap; sync latency grows with Applications", "pkg/naming/tenant_resources.go:23; infra/helm/argocd/values.yaml:35", "Observed"},
		{"tenancy", "namespaces and quotas", "one namespace per project environment with a ResourceQuota of 4 CPU and 8Gi requested; LimitRange default 100m/128Mi",
			"20 two-replica apps per environment; each app of the run has its own project", "operators/internal/environment/environment_quota.go:58-81", "Observed"},
		{"plans", "plan limits (HTTP 402)", "projects: starter 1, pro 10, team 10, enterprise none; apps per project: 3, 10, 20 (soft), none; replicas per app: 2, 5, 10, none",
			"apps per tenant, not per platform: the run puts its tenants on pro with 5 apps each", "api/internal/db/migrations/000032_plan_caps_m2.up.sql:48-50; 000002", "Observed"},
		{"observability", "metrics store", "Prometheus on core, 15 days, series labelled cluster; kube-state-metrics on core, build and the cells, not on secrets",
			"what the run reads per cluster; secrets comes from its API", "infra/helm/monitoring/values-metrics-store.yaml.gotmpl:55-66", "Observed"},
	}
}
