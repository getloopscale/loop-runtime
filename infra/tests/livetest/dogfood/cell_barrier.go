// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

// The cell barrier journey's reads (#1296, #1538): the barrier server's pods and disruption
// budget on a cell that delivers by operator, and the answer its namespace exclusion gives.

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	// BarrierDeployment is the barrier server (charts/loop-runtime-admission-policies,
	// templates/cell-barrier.yaml), in PlatformNamespace.
	BarrierDeployment = "loop-runtime-barrier"
	// BarrierExclusionWebhook refuses a CREATE in an environment's namespace by anyone but the
	// operator and the users the namespace exclusion lets in (operators/internal/exclusion).
	BarrierExclusionWebhook = "objects.exclusive.runtime.getloopscale.com"
	// BarrierEnvironmentLabel marks an environment's namespace (exclusion.ExclusiveLabel).
	BarrierEnvironmentLabel = "runtime.getloopscale.com/environment"
)

// BarrierPod is one pod of the barrier server.
type BarrierPod struct {
	Name  string
	Node  string
	Zone  string
	Ready bool
}

// BarrierPods lists the barrier server's pods on cell, with the node and zone each runs on.
func BarrierPods(ctx context.Context, kubectl Kubectl, cell string) ([]BarrierPod, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", PlatformNamespace, "get", "pods",
		"-l", "app.kubernetes.io/name="+BarrierDeployment,
		"-o", `jsonpath={range .items[*]}{.metadata.name}{" "}{.spec.nodeName}{" "}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`)
	if err != nil {
		return nil, fmt.Errorf("%s: list the barrier's pods: %w", cell, err)
	}
	var pods []BarrierPod
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		pod := BarrierPod{Name: fields[0]}
		if len(fields) > 1 {
			pod.Node = fields[1]
		}
		pod.Ready = len(fields) > 2 && fields[2] == "True"
		pods = append(pods, pod)
	}
	zones := map[string]string{}
	for i, pod := range pods {
		if pod.Node == "" {
			continue
		}
		zone, ok := zones[pod.Node]
		if !ok {
			zone, err = kubectl(ctx, "--context", cell, "get", "node", pod.Node,
				"-o", `jsonpath={.metadata.labels.topology\.kubernetes\.io/zone}`)
			if err != nil {
				return nil, fmt.Errorf("%s: read the zone of node %s: %w", cell, pod.Node, err)
			}
			zones[pod.Node] = strings.TrimSpace(zone)
		}
		pods[i].Zone = zones[pod.Node]
	}
	return pods, nil
}

// CheckBarrierSpread says why pods are not replicas Ready pods on as many nodes, or nil: the
// barrier's registrations fail closed, so the cell stays writable through a node's loss only
// when no two pods share one.
func CheckBarrierSpread(pods []BarrierPod, replicas int) error {
	var nodes []string
	var problems []string
	for _, pod := range pods {
		if !pod.Ready {
			problems = append(problems, pod.Name+" is not Ready")
			continue
		}
		if slices.Contains(nodes, pod.Node) {
			problems = append(problems, pod.Name+" shares node "+pod.Node)
			continue
		}
		nodes = append(nodes, pod.Node)
	}
	if len(nodes) != replicas {
		problems = append(problems, fmt.Sprintf("%d pods, %d Ready on distinct nodes, want %d", len(pods), len(nodes), replicas))
	}
	if len(problems) > 0 {
		return fmt.Errorf("the barrier is not spread: %s", strings.Join(problems, "; "))
	}
	return nil
}

// BarrierBudget reads the barrier's PodDisruptionBudget on cell: the pods it keeps and the
// healthy pods it counts.
func BarrierBudget(ctx context.Context, kubectl Kubectl, cell string) (minAvailable, healthy int, err error) {
	out, err := kubectl(ctx, "--context", cell, "-n", PlatformNamespace, "get", "poddisruptionbudget", BarrierDeployment,
		"-o", `jsonpath={.spec.minAvailable} {.status.currentHealthy}`)
	if err != nil {
		return 0, 0, fmt.Errorf("%s: read the barrier's disruption budget: %w", cell, err)
	}
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("%s: the barrier's disruption budget reads %q, want <minAvailable> <currentHealthy>", cell, out)
	}
	if minAvailable, err = strconv.Atoi(fields[0]); err != nil {
		return 0, 0, fmt.Errorf("%s: the barrier's disruption budget keeps %q pods, not a number", cell, fields[0])
	}
	if healthy, err = strconv.Atoi(fields[1]); err != nil {
		return 0, 0, fmt.Errorf("%s: the barrier's disruption budget counts %q healthy pods, not a number", cell, fields[1])
	}
	return minAvailable, healthy, nil
}

// CheckExclusionRefusal says why err is not the namespace exclusion refusing a CREATE, or nil.
// The webhook fails closed, so a refusal because the API server could not call it says
// "failed calling webhook": that is the barrier down, not the barrier deciding.
func CheckExclusionRefusal(err error) error {
	if err == nil {
		return fmt.Errorf("the CREATE was admitted: %s did not refuse it", BarrierExclusionWebhook)
	}
	msg := err.Error()
	if strings.Contains(msg, "failed calling webhook") {
		return fmt.Errorf("the API server could not call the barrier: %s", msg)
	}
	if !strings.Contains(msg, `admission webhook "`+BarrierExclusionWebhook+`" denied the request`) {
		return fmt.Errorf("the CREATE failed, but not by %s: %s", BarrierExclusionWebhook, msg)
	}
	return nil
}
