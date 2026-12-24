// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/buildisolation"
)

// Node autoscaling (getloopscale/infra-modules#81). A node group of EKS keeps the size it was
// created with, so preprod's build steps and tenant pods waited for CPU that never came, and the
// groups were grown by hand. Every preprod cluster runs Karpenter: it starts nodes for pending pods
// and gives them back once they are empty or underused. infra-live creates its AWS side and hands
// the install what it made, per cluster, in LOOP_RUNTIME_AUTOSCALING (scripts/preprod-outputs.sh,
// from the eks-cluster module's `autoscaling` output); these tests feed it what that output looks
// like.

// preprodAutoscalingClusters are the clusters of preprod, by the name their helmfile sync gives them.
var preprodAutoscalingClusters = []string{"core", "build", "cell-0", "cell-1", "secrets"}

// preprodAutoscaling is LOOP_RUNTIME_AUTOSCALING as infra-live writes it for preprod.
var preprodAutoscaling = func() string {
	pools := map[string]map[string]any{
		"core":    {"general": autoscalingPool([]string{"on-demand"}, 4, "WhenEmpty")},
		"build":   {"general": buildPool(autoscalingPool([]string{"spot", "on-demand"}, 12, "WhenEmpty"))},
		"cell-0":  {"general": autoscalingPool([]string{"on-demand"}, 6, "WhenEmptyOrUnderutilized")},
		"cell-1":  {"general": autoscalingPool([]string{"on-demand"}, 6, "WhenEmptyOrUnderutilized")},
		"secrets": {"general": autoscalingPool([]string{"on-demand"}, 2, "WhenEmpty")},
	}
	all := map[string]any{}
	for _, cluster := range preprodAutoscalingClusters {
		name := "loop-runtime-preprod-" + cluster
		all[cluster] = map[string]any{
			"cluster_name":        name,
			"controller_role_arn": "arn:aws:iam::697741969364:role/" + name + "-karpenter",
			"interruption_queue":  name + "-karpenter",
			"instance_profile":    name + "-karpenter-node",
			"node_role_name":      name + "-karpenter-node",
			"subnet_ids":          []string{"subnet-0preprod" + cluster + "a", "subnet-0preprod" + cluster + "b"},
			"security_group_ids":  []string{"sg-0node" + cluster},
			"ami_alias":           "al2023@v20261210",
			"tags":                map[string]string{"loopscale:env": "preprod", "layer": "compute"},
			"node_pools":          pools[cluster],
		}
	}
	b, err := json.Marshal(all)
	if err != nil {
		panic(err)
	}
	return string(b)
}()

func autoscalingPool(capacity []string, cpu int, consolidation string) map[string]any {
	return map[string]any{
		"instance_types":          []string{"m7i.large", "m7i.xlarge", "m7i-flex.large", "m7i-flex.xlarge", "m6i.large", "m6i.xlarge", "m6a.large", "m6a.xlarge", "m5.large", "m5.xlarge"},
		"capacity_types":          capacity,
		"cpu_limit":               cpu,
		"memory_limit_gib":        cpu * 4,
		"consolidation_policy":    consolidation,
		"consolidate_after":       "2m",
		"disruption_budget_nodes": "1",
		"disk_size":               50,
		"labels":                  map[string]string{},
	}
}

// buildPool is a pool as infra-live writes the build cluster's: its nodes run tenant code alone
// (#1376).
func buildPool(pool map[string]any) map[string]any {
	pool["labels"] = map[string]string{buildisolation.PoolLabelKey: buildisolation.PoolUntrusted}
	pool["taints"] = []map[string]string{{"key": buildisolation.PoolTaintKey, "value": buildisolation.PoolUntrusted, "effect": "NoSchedule"}}
	return pool
}

// What the account's service control policies allow: no GPU or accelerated family, nothing of
// 8xlarge or more (nor metal), and no reserved capacity.
var (
	scpAllowedSize   = regexp.MustCompile(`^[a-z][a-z0-9-]*\.(nano|micro|small|medium|large|xlarge|2xlarge|3xlarge|4xlarge|6xlarge)$`)
	scpRefusedFamily = regexp.MustCompile(`^(p[0-9]|g[0-9]|gr[0-9]|inf[0-9]|trn[0-9]|dl[0-9]|f[0-9]|vt[0-9])`)
)

// autoscalingHelmfile is the helmfile and the environment that sync one preprod cluster.
func autoscalingHelmfile(cluster string) (string, []string) {
	switch {
	case strings.HasPrefix(cluster, "cell-"):
		return "cell.helmfile.yaml.gotmpl", preprodOutputsForCell(cluster)
	default:
		return cluster + ".helmfile.yaml.gotmpl", preprodOutputs
	}
}

func TestEveryPreprodClusterRunsTheNodeAutoscaler(t *testing.T) {
	for _, cluster := range preprodAutoscalingClusters {
		t.Run(cluster, func(t *testing.T) {
			helmfile, env := autoscalingHelmfile(cluster)
			installed := map[string]bool{}
			for _, r := range listReleases(t, helmfile, "preprod", env) {
				if r.Installed && r.Namespace == "kube-system" {
					installed[r.Name] = true
				}
			}
			for _, want := range []string{"platform-priority-class", "karpenter-crd", "karpenter", "karpenter-nodes"} {
				if !installed[want] {
					t.Errorf("preprod %s installs no kube-system/%s", cluster, want)
				}
			}

			values := helmfileValues(t, helmfile, "preprod", "karpenter", env...)
			name := "loop-runtime-preprod-" + cluster
			for path, want := range map[string]any{
				"settings.clusterName":       name,
				"settings.interruptionQueue": name + "-karpenter",
				"serviceAccount.name":        "karpenter",
				// Above every pod a tenant or the platform runs at, so the autoscaler is never
				// the pod that waits for room.
				"priorityClassName": "loop-runtime-platform",
			} {
				if got := dig(values, pathKeys(path)...); got != want {
					t.Errorf("preprod %s: karpenter %s = %v, want %v", cluster, path, got, want)
				}
			}
			region := ""
			for _, e := range asSlice(dig(values, "controller", "env")) {
				if dig(e, "name") == "AWS_REGION" {
					region = fmt.Sprint(dig(e, "value"))
				}
			}
			if region != "us-east-1" {
				t.Errorf("preprod %s: the controller's AWS_REGION is %q; with IMDS closed to pods it cannot find it", cluster, region)
			}
			if dig(values, "controller", "resources", "requests", "cpu") == nil || dig(values, "controller", "resources", "limits", "memory") == nil {
				t.Errorf("preprod %s: the controller asks for no CPU or sets no memory limit, so it may not fit or may starve its node", cluster)
			}

			rendered := helmfileTemplate(t, helmfile, "preprod", "karpenter-nodes", "infra/helm/karpenter-nodes", env...)
			pools := renderedObjectsOfKind(t, rendered, "NodePool")
			if len(pools) == 0 {
				t.Fatalf("preprod %s: karpenter-nodes renders no NodePool", cluster)
			}
			classes := map[string]map[string]any{}
			for _, c := range renderedObjectsOfKind(t, rendered, "EC2NodeClass") {
				classes[fmt.Sprint(dig(c, "metadata", "name"))] = c
			}
			for _, pool := range pools {
				checkNodePoolIsBounded(t, cluster, pool)
				ref := fmt.Sprint(dig(pool, "spec", "template", "spec", "nodeClassRef", "name"))
				class, ok := classes[ref]
				if !ok {
					t.Errorf("preprod %s: NodePool %v names EC2NodeClass %s, which is not rendered", cluster, dig(pool, "metadata", "name"), ref)
					continue
				}
				if got := dig(class, "spec", "instanceProfile"); got != name+"-karpenter-node" {
					t.Errorf("preprod %s: EC2NodeClass %s starts nodes with instance profile %v, want %s-karpenter-node", cluster, ref, got, name)
				}
				if got := dig(class, "spec", "tags", "loopscale:env"); got != "preprod" {
					t.Errorf("preprod %s: the nodes of %s carry loopscale:env=%v; the teardown and the cost guard find them by it", cluster, ref, got)
				}
				if got := dig(class, "spec", "metadataOptions", "httpTokens"); got != "required" {
					t.Errorf("preprod %s: %s does not require IMDSv2 (httpTokens %v)", cluster, ref, got)
				}
				ids := []string{}
				for _, term := range asSlice(dig(class, "spec", "securityGroupSelectorTerms")) {
					ids = append(ids, fmt.Sprint(dig(term, "id")))
				}
				if !slices.Equal(ids, []string{"sg-0node" + cluster}) {
					t.Errorf("preprod %s: %s selects security groups %v, want the cluster's node groups' own", cluster, ref, ids)
				}
			}
		})
	}
}

// checkNodePoolIsBounded fails unless the pool has a CPU and a memory limit and draws only from
// types and capacity the account's SCPs allow.
func checkNodePoolIsBounded(t *testing.T, cluster string, pool map[string]any) {
	t.Helper()
	name := dig(pool, "metadata", "name")
	if dig(pool, "spec", "limits", "cpu") == nil || dig(pool, "spec", "limits", "memory") == nil {
		t.Errorf("preprod %s: NodePool %v has no CPU or no memory limit, so nothing bounds what it costs", cluster, name)
	}
	var types, capacity []string
	for _, req := range asSlice(dig(pool, "spec", "template", "spec", "requirements")) {
		values := []string{}
		for _, v := range asSlice(dig(req, "values")) {
			values = append(values, fmt.Sprint(v))
		}
		switch dig(req, "key") {
		case "node.kubernetes.io/instance-type":
			if dig(req, "operator") == "In" {
				types = values
			}
		case "karpenter.sh/capacity-type":
			capacity = values
		}
	}
	if len(types) == 0 {
		t.Errorf("preprod %s: NodePool %v does not list its instance types, so any type, GPU or 8xlarge included, may start", cluster, name)
	}
	for _, typ := range types {
		if !scpAllowedSize.MatchString(typ) || scpRefusedFamily.MatchString(typ) {
			t.Errorf("preprod %s: NodePool %v allows %s, which the account SCPs refuse", cluster, name, typ)
		}
	}
	if len(capacity) == 0 {
		t.Errorf("preprod %s: NodePool %v does not name its capacity types", cluster, name)
	}
	for _, c := range capacity {
		if c != "spot" && c != "on-demand" {
			t.Errorf("preprod %s: NodePool %v allows capacity %s; the account SCPs allow spot and on-demand only", cluster, name, c)
		}
	}
}

// The emulator's kind clusters cannot start a machine: staging runs no autoscaler.
func TestStagingRunsNoNodeAutoscaler(t *testing.T) {
	for _, helmfile := range platformHelmfiles {
		for _, r := range listReleases(t, helmfile, "staging", slices.Concat(helmfileBuildEnv, stagingOutputs)) {
			if r.Installed && strings.HasPrefix(r.Name, "karpenter") {
				t.Errorf("staging %s installs %s; the emulator starts no machine", helmfile, r.Name)
			}
		}
	}
}

// The chart refuses a pool the account would refuse or that has no ceiling, whatever reaches it.
func TestNodePoolChartRefusesUnboundedOrRefusedCapacity(t *testing.T) {
	chart := filepath.Join(repoRoot(t), "infra", "helm", "karpenter-nodes")
	base := func(mutate func(pool map[string]any)) string {
		pool := autoscalingPool([]string{"on-demand"}, 4, "WhenEmpty")
		mutate(pool)
		values := map[string]any{
			"cluster_name":       "loop-runtime-test-core",
			"instance_profile":   "loop-runtime-test-core-karpenter-node",
			"subnet_ids":         []string{"subnet-0a"},
			"security_group_ids": []string{"sg-0a"},
			"ami_alias":          "al2023@v20261210",
			"tags":               map[string]string{"loopscale:env": "test"},
			"node_pools":         map[string]any{"general": pool},
		}
		b, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "values.json")
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if _, err := renderChartE(t, chart, "karpenter-nodes", nil, base(func(map[string]any) {})); err != nil {
		t.Fatalf("a bounded pool of allowed types is refused: %v", err)
	}
	for name, mutate := range map[string]func(map[string]any){
		"a GPU type":         func(p map[string]any) { p["instance_types"] = []string{"g6.xlarge"} },
		"an 8xlarge type":    func(p map[string]any) { p["instance_types"] = []string{"m7i.8xlarge"} },
		"metal":              func(p map[string]any) { p["instance_types"] = []string{"m7i.metal-24xl"} },
		"no instance type":   func(p map[string]any) { p["instance_types"] = []string{} },
		"reserved capacity":  func(p map[string]any) { p["capacity_types"] = []string{"reserved"} },
		"no CPU limit":       func(p map[string]any) { delete(p, "cpu_limit") },
		"a zero CPU limit":   func(p map[string]any) { p["cpu_limit"] = 0 },
		"no memory limit":    func(p map[string]any) { delete(p, "memory_limit_gib") },
		"an unknown policy":  func(p map[string]any) { p["consolidation_policy"] = "Always" },
		"no capacity type":   func(p map[string]any) { p["capacity_types"] = []string{} },
		"an empty budget":    func(p map[string]any) { p["disruption_budget_nodes"] = "" },
		"no consolidateWait": func(p map[string]any) { p["consolidate_after"] = "" },
	} {
		if _, err := renderChartE(t, chart, "karpenter-nodes", nil, base(mutate)); err == nil {
			t.Errorf("karpenter-nodes renders a pool with %s", name)
		}
	}
}

func pathKeys(path string) []any {
	var keys []any
	for _, k := range strings.Split(path, ".") {
		keys = append(keys, k)
	}
	return keys
}

// The nodes grow when pods wait, and pods wait only when something asks for more of them: the
// API, which takes every request of the console and the CLI, scales on CPU in preprod.
func TestPreprodScalesTheAPIOnCPU(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-api", "charts/loop-runtime-api", preprodOutputs...)
	hpas := renderedObjectsOfKind(t, rendered, "HorizontalPodAutoscaler")
	if len(hpas) != 1 {
		t.Fatalf("preprod's loop-runtime-api renders %d HorizontalPodAutoscalers, want 1", len(hpas))
	}
	hpa := hpas[0]
	if got := dig(hpa, "spec", "scaleTargetRef", "kind"); got != "Deployment" {
		t.Errorf("the API's autoscaler targets a %v", got)
	}
	var minReplicas, maxReplicas int
	fmt.Sscan(fmt.Sprint(dig(hpa, "spec", "minReplicas")), &minReplicas)
	fmt.Sscan(fmt.Sprint(dig(hpa, "spec", "maxReplicas")), &maxReplicas)
	if minReplicas < 2 || maxReplicas <= minReplicas {
		t.Errorf("the API scales between %v and %v replicas; it needs two to survive a node and room above them", minReplicas, maxReplicas)
	}
	for _, d := range renderedObjectsOfKind(t, rendered, "Deployment") {
		if dig(d, "spec", "replicas") != nil {
			t.Errorf("Deployment %v fixes its replicas, which every sync would put back over the autoscaler", dig(d, "metadata", "name"))
		}
	}
}
