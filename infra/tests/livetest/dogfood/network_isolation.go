// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
)

// AppAddresses is where an app of one environment answers inside its cell: the addresses
// another workload would try if the network let it.
type AppAddresses struct {
	Cell      string
	Namespace string
	PodIPs    []string
	// Service is the app's stable Service, the one its route sends traffic to.
	Service   string
	ServiceIP string
}

// ServiceDNSName is the cluster DNS name of the app's stable Service.
func (a AppAddresses) ServiceDNSName() string {
	return a.Service + "." + a.Namespace + ".svc.cluster.local"
}

// InClusterAddresses reads the pod addresses and the stable Service address of an app's
// Rollout from the first cell that runs it.
func InClusterAddresses(ctx context.Context, kubectl Kubectl, cells []string, namespace, rollout string) (AppAddresses, error) {
	if len(cells) == 0 {
		return AppAddresses{}, fmt.Errorf("no cell context to read the app from: set %s to the kubectl contexts of the cells", CellContextsEnv)
	}
	service := rollout + "-stable"
	var failures []string
	for _, cell := range cells {
		pods, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "pods", "-l", "app="+rollout,
			"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].status.podIP}")
		if err != nil {
			failures = append(failures, cell+": "+err.Error())
			continue
		}
		podIPs := strings.Fields(pods)
		if len(podIPs) == 0 {
			failures = append(failures, cell+": no running pod")
			continue
		}
		for _, ip := range podIPs {
			if net.ParseIP(ip) == nil {
				return AppAddresses{}, fmt.Errorf("%s: pod address %q of %s/%s is not an IP", cell, ip, namespace, rollout)
			}
		}
		serviceIP, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "service", service, "-o", "jsonpath={.spec.clusterIP}")
		if err != nil {
			return AppAddresses{}, fmt.Errorf("%s: %w", cell, err)
		}
		serviceIP = strings.TrimSpace(serviceIP)
		if net.ParseIP(serviceIP) == nil {
			return AppAddresses{}, fmt.Errorf("%s: service %s/%s has no cluster IP: %q", cell, namespace, service, serviceIP)
		}
		return AppAddresses{Cell: cell, Namespace: namespace, PodIPs: podIPs, Service: service, ServiceIP: serviceIP}, nil
	}
	return AppAddresses{}, fmt.Errorf("no cell runs %s/%s: %s", namespace, rollout, strings.Join(failures, "; "))
}

// NamespacePolicies sums up the NetworkPolicies of one namespace: whether one of them
// selects every pod for both directions with no rule (a default deny), and where the
// ingress rules of all of them admit traffic from.
type NamespacePolicies struct {
	DenyAll bool
	// IngressFrom lists each source an ingress rule admits: "namespace <name>" for a
	// namespace named by kubernetes.io/metadata.name, "this namespace" for a pod selector
	// alone, "ipBlock <cidr>" for an address range, and "any namespace" or "any source" for
	// a selector or rule that admits more than one named namespace. Sorted, no duplicates.
	IngressFrom []string
}

type networkPolicyList struct {
	Items []struct {
		Spec struct {
			PodSelector labelSelector `json:"podSelector"`
			PolicyTypes []string      `json:"policyTypes"`
			Ingress     []struct {
				From []struct {
					NamespaceSelector *labelSelector `json:"namespaceSelector"`
					PodSelector       *labelSelector `json:"podSelector"`
					IPBlock           *struct {
						CIDR string `json:"cidr"`
					} `json:"ipBlock"`
				} `json:"from"`
			} `json:"ingress"`
			Egress []json.RawMessage `json:"egress"`
		} `json:"spec"`
	} `json:"items"`
}

type labelSelector struct {
	MatchLabels      map[string]string `json:"matchLabels"`
	MatchExpressions []json.RawMessage `json:"matchExpressions"`
}

func (s labelSelector) empty() bool { return len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0 }

// ReadNamespacePolicies reads the NetworkPolicies of a namespace on one cell.
func ReadNamespacePolicies(ctx context.Context, kubectl Kubectl, cell, namespace string) (NamespacePolicies, error) {
	out, err := kubectl(ctx, "--context", cell, "-n", namespace, "get", "networkpolicies", "-o", "json")
	if err != nil {
		return NamespacePolicies{}, err
	}
	var list networkPolicyList
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return NamespacePolicies{}, fmt.Errorf("the NetworkPolicies of %s on %s are not JSON: %w", namespace, cell, err)
	}
	var summary NamespacePolicies
	sources := map[string]bool{}
	for _, policy := range list.Items {
		spec := policy.Spec
		types := strings.Join(spec.PolicyTypes, ",")
		if spec.PodSelector.empty() && strings.Contains(types, "Ingress") && strings.Contains(types, "Egress") &&
			len(spec.Ingress) == 0 && len(spec.Egress) == 0 {
			summary.DenyAll = true
		}
		for _, rule := range spec.Ingress {
			if len(rule.From) == 0 {
				sources["any source"] = true
			}
			for _, peer := range rule.From {
				switch {
				case peer.IPBlock != nil:
					sources["ipBlock "+peer.IPBlock.CIDR] = true
				case peer.NamespaceSelector != nil:
					name, named := peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]
					if named && len(peer.NamespaceSelector.MatchLabels) == 1 && len(peer.NamespaceSelector.MatchExpressions) == 0 {
						sources["namespace "+name] = true
					} else {
						sources["any namespace"] = true
					}
				default:
					sources["this namespace"] = true
				}
			}
		}
	}
	for source := range sources {
		summary.IngressFrom = append(summary.IngressFrom, source)
	}
	sort.Strings(summary.IngressFrom)
	return summary, nil
}
