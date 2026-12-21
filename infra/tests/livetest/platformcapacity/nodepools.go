// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// NodePool is one Karpenter NodePool as a cluster holds it: its limits and the capacity
// types it may start.
type NodePool struct {
	Name          string   `json:"name"`
	CPULimit      string   `json:"cpu_limit"`
	MemoryLimit   string   `json:"memory_limit"`
	CapacityTypes []string `json:"capacity_types"`
}

// ClusterNodePools is the NodePools of one cluster, or why they could not be read.
type ClusterNodePools struct {
	Cluster string     `json:"cluster"`
	Pools   []NodePool `json:"pools"`
	Error   string     `json:"error,omitempty"`
}

// NodePoolSampler reads the Karpenter NodePools of every cluster. A Sampler may be one; the
// run then reads them when it begins and the capacity model states them.
type NodePoolSampler interface {
	NodePools(ctx context.Context) []ClusterNodePools
}

type nodePoolList struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			Limits   map[string]string `json:"limits"`
			Template struct {
				Spec struct {
					Requirements []struct {
						Key    string   `json:"key"`
						Values []string `json:"values"`
					} `json:"requirements"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	} `json:"items"`
}

// NodePools reads the NodePools of every cluster of Contexts side by side. A cluster that
// does not answer is in the result with its error.
func (s ClusterSampler) NodePools(ctx context.Context) []ClusterNodePools {
	out := make([]ClusterNodePools, len(s.Contexts))
	var wg sync.WaitGroup
	for i, name := range s.Contexts {
		wg.Add(1)
		go func() { defer wg.Done(); out[i] = kubectlNodePools(ctx, s.Kubectl, name) }()
	}
	wg.Wait()
	return out
}

func kubectlNodePools(ctx context.Context, kubectl Kubectl, name string) ClusterNodePools {
	c := ClusterNodePools{Cluster: name}
	raw, err := kubectl(ctx, "--context", name, "--request-timeout=60s", "get", "nodepools.karpenter.sh", "-o", "json")
	if err != nil {
		c.Error = err.Error()
		return c
	}
	var list nodePoolList
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		c.Error = "the NodePools are not JSON: " + err.Error()
		return c
	}
	for _, item := range list.Items {
		p := NodePool{Name: item.Metadata.Name, CPULimit: item.Spec.Limits["cpu"], MemoryLimit: item.Spec.Limits["memory"]}
		for _, r := range item.Spec.Template.Spec.Requirements {
			if r.Key == "karpenter.sh/capacity-type" {
				p.CapacityTypes = r.Values
			}
		}
		c.Pools = append(c.Pools, p)
	}
	return c
}

// The rows of the capacity model that state the NodePools the run read.

const (
	poolsRead    = "Observed (read from the cluster at run start)"
	poolsNotRead = "the run did not read the NodePools"
	// A large node has 1930m allocatable, 250m of it taken by daemonsets (capacity run
	// 50612388797); a default app is two pods of 100m.
	largeNodeCores, largeNodeAppMilli, appPodMilli, systemNodeGroupApps = 2, 1930 - 250, 100, 17
	buildStepMilli                                                      = 500
)

// poolCores is the sum of a cluster's NodePools' CPU limits, in cores.
func poolCores(c ClusterNodePools) float64 {
	var milli int64
	for _, p := range c.Pools {
		milli += quantity(p.CPULimit).MilliValue()
	}
	return float64(milli) / 1000
}

func cores(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func notRead(c ClusterNodePools) string {
	// The reason goes into a Markdown table row: one line, no column separator.
	reason := strings.NewReplacer("\n", " ", "|", "/").Replace(c.Error)
	return fmt.Sprintf("%s: NodePools not read (%s)", c.Cluster, reason)
}

// describePools states each cluster's NodePools, or why they were not read.
func describePools(pools []ClusterNodePools) string {
	var parts []string
	for _, c := range pools {
		switch {
		case c.Error != "":
			parts = append(parts, notRead(c))
		case len(c.Pools) == 0:
			parts = append(parts, c.Cluster+": no NodePool")
		}
		for _, p := range c.Pools {
			capacity := strings.Join(p.CapacityTypes, " or ")
			if capacity == "" {
				capacity = "any capacity type"
			}
			parts = append(parts, fmt.Sprintf("%s: pool %s, CPU limit %s, memory %s, %s", c.Cluster, p.Name, p.CPULimit, p.MemoryLimit, capacity))
		}
	}
	return strings.Join(parts, "; ")
}

func readLabel(pools []ClusterNodePools) string {
	var missing []string
	for _, c := range pools {
		if c.Error != "" {
			missing = append(missing, c.Cluster)
		}
	}
	if len(missing) == 0 {
		return poolsRead
	}
	return poolsRead + "; not read: " + strings.Join(missing, ", ")
}

func nodesRow(pools []ClusterNodePools) Limit {
	l := Limit{Tier: "compute", Limit: "nodes",
		Source: "nodepools.karpenter.sh on each cluster at run start (node_pools in capacity.json); infra/helm/karpenter-nodes"}
	if pools == nil {
		l.Value, l.Bound, l.Label = "Karpenter on every cluster; "+poolsNotRead+", so their limits are not stated", "unknown: "+poolsNotRead, "not read"
		return l
	}
	var grow []string
	for _, c := range pools {
		switch {
		case !isCell(c.Cluster):
		case c.Error != "":
			grow = append(grow, c.Cluster+": unknown, its NodePools were not read")
		default:
			grow = append(grow, fmt.Sprintf("%s grows by %s vCPU", c.Cluster, cores(poolCores(c))))
		}
	}
	l.Value = "Karpenter on every cluster, NodePools as read: " + describePools(pools)
	l.Bound = "for apps, " + strings.Join(grow, "; ") + "; a pod Pending past a pool's limit stays Pending"
	l.Label = readLabel(pools)
	return l
}

func appPodsPerCellRow(pools []ClusterNodePools) Limit {
	l := Limit{Tier: "compute", Limit: "app pods per cell",
		Source: "infra-live:tests/preprod_cells_fit_validation_apps_test.sh:8-16; node_pools in capacity.json; capacity run 50612388797 (1930m on a t3.large)"}
	const room = "the system node group's room, about 35 app pods measured on 2026-12-19 before Karpenter, plus the cell's NodePool, filled with large nodes of 1930m allocatable less 250m of daemonsets each"
	if pools == nil {
		l.Value, l.Bound, l.Label = room+"; "+poolsNotRead, "unknown: "+poolsNotRead, "Reported (35, measured); pool limits not read"
		return l
	}
	var value, bound []string
	total, unread := 0, false
	for _, c := range pools {
		if !isCell(c.Cluster) {
			continue
		}
		if c.Error != "" {
			unread = true
			value = append(value, c.Cluster+": NodePools not read")
			bound = append(bound, c.Cluster+" unknown, its NodePools were not read")
			continue
		}
		limit := poolCores(c)
		nodes := int(limit / largeNodeCores)
		milli := nodes * largeNodeAppMilli
		pods := milli / appPodMilli
		apps := pods/2 + systemNodeGroupApps
		total += apps
		value = append(value, fmt.Sprintf("%s: a %s vCPU limit is %d large nodes, so %dm, %d app pods at 100m", c.Cluster, cores(limit), nodes, milli, pods))
		bound = append(bound, fmt.Sprintf("%s about %d apps (%d from the pool, %d from the system node group)", c.Cluster, apps, pods/2, systemNodeGroupApps))
	}
	where := "on the cells"
	if unread {
		where = "on the cells whose NodePools were read"
	}
	l.Value = room + ": " + strings.Join(value, "; ")
	l.Bound = fmt.Sprintf("%s; about %d %s, two 100m pods an app; the run's Pending pods say", strings.Join(bound, ", "), total, where)
	l.Label = "pool limits " + readLabel(pools) + "; 35 Reported (measured); bound Inferred"
	return l
}

func buildPoolRow(pools []ClusterNodePools) Limit {
	l := Limit{Tier: "builds", Limit: "build pool", Source: "node_pools in capacity.json (build)"}
	const head, step = "the build cluster's system nodes plus its NodePool", "a build step's BuildKit asks 500m"
	build := ClusterNodePools{Cluster: "build", Error: "the run has no context for build"}
	if pools == nil {
		build.Error = poolsNotRead
	}
	for _, c := range pools {
		if c.Cluster == "build" {
			build = c
		}
	}
	if build.Error != "" {
		l.Value = fmt.Sprintf("%s; %s; %s", head, notRead(build), step)
		l.Bound, l.Label = "unknown: the build pool's limit was not read", "not read, bound unknown"
		return l
	}
	limit := poolCores(build)
	l.Value = fmt.Sprintf("%s, up to %s vCPU; %s", head, cores(limit), step)
	l.Bound = fmt.Sprintf("about %d more build steps at once by CPU: sets time to ACTIVE under a burst", int(limit*1000)/buildStepMilli)
	l.Label = poolsRead + ", bound Inferred"
	return l
}
