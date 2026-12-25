// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ErrNotServing: a router does not serve the weights asked for.
var ErrNotServing = errors.New("routes: a router does not serve the weights")

// weightedService is a service of Traefik's /api/rawdata with what ServesWeights reads: its
// weighted children and the Kubernetes objects it was built from.
type weightedService struct {
	Status   string   `json:"status"`
	UsedBy   []string `json:"usedBy"`
	Weighted *struct {
		Services []struct {
			Name   string `json:"name"`
			Weight *int64 `json:"weight"`
		} `json:"services"`
	} `json:"weighted"`
	LoadBalancer *struct {
		Servers []struct {
			URL    string `json:"url"`
			Fenced bool   `json:"fenced"`
		} `json:"servers"`
	} `json:"loadBalancer"`
	Metadata *struct {
		Kubernetes *struct {
			Sources []struct {
				Group     string `json:"group"`
				Kind      string `json:"kind"`
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
				Path      string `json:"path"`
			} `json:"sources"`
		} `json:"kubernetes"`
	} `json:"metadata"`
}

// usable tells whether svc has a server that is not fenced and whose address is among ready,
// the ready endpoints of its Service as the API server has them now: Traefik keeps the
// endpoints of a terminating pod as fenced servers and sends them nothing new, a balancer with
// only fenced servers answers 503 (pkg/server/service/loadbalancer/wrr/wrr.go, v3.8.2), and a
// replica that has not installed the last EndpointSlice change may still hold an address that
// is gone.
func (svc weightedService) usable(ready map[string]bool) bool {
	if svc.LoadBalancer == nil {
		return false
	}
	// The balancer sends to every server not fenced, so each of them must be ready at the
	// address and port it is sent to; one ready server does not cover another that is gone.
	usable := false
	for _, server := range svc.LoadBalancer.Servers {
		if server.Fenced {
			continue
		}
		u, err := url.Parse(server.URL)
		if err != nil || !ready[u.Host] {
			return false
		}
		usable = true
	}
	return usable
}

// rawRouter is a router of Traefik's /api/rawdata with what ServesWeights reads.
type rawRouter struct {
	Rule     string   `json:"rule"`
	Service  string   `json:"service"`
	Priority int64    `json:"priority"`
	Status   string   `json:"status"`
	Using    []string `json:"using"`
}

// rank is the router's priority as Traefik orders routers: an unset priority is the length
// of the rule (pkg/muxer/http/mux.go, v3.8.2).
func (r rawRouter) rank() int64 {
	if r.Priority == 0 {
		return int64(len(r.Rule))
	}
	return r.Priority
}

// competes tells whether r and o match the same requests on a common entry point. Rules are
// compared as written: the promotion writes its stable and weighted routes with one rule, and
// a router of another rule matching the same requests is not detected here.
func (r rawRouter) competes(o rawRouter) bool {
	if r.Rule != o.Rule {
		return false
	}
	for _, ep := range r.Using {
		if slices.Contains(o.Using, ep) {
			return true
		}
	}
	return false
}

// carried tells why the weighted service carries no traffic of rule on the replica, or nil
// when an enabled router of rule routes to it and no other enabled router of the same rule, on
// a common entry point, ranks as high. A router of another rule (another host) proves nothing
// about the promoted one.
func carried(routers map[string]rawRouter, wrr weightedService, rule, entryPoint string) error {
	err := fmt.Errorf("no enabled route of rule %s on entry point %s uses it", rule, entryPoint)
	for _, name := range wrr.UsedBy {
		r, ok := routers[name]
		if !ok || r.Status != "enabled" || r.Rule != rule || !slices.Contains(r.Using, entryPoint) {
			continue
		}
		err = nil
		for other, o := range routers {
			if other != name && o.Status == "enabled" && r.competes(o) && o.rank() >= r.rank() {
				err = fmt.Errorf("router %s outranks its route %s", other, name)
				break
			}
		}
		if err == nil {
			return nil
		}
	}
	return err
}

// builtFrom tells whether svc was built from the object kind namespace/name at path.
func (svc weightedService) builtFrom(group, kind, namespace, name, path string) bool {
	if svc.Metadata == nil || svc.Metadata.Kubernetes == nil {
		return false
	}
	for _, src := range svc.Metadata.Kubernetes.Sources {
		if src.Group == group && src.Kind == kind && src.Namespace == namespace && src.Name == name && src.Path == path {
			return true
		}
	}
	return false
}

// service is the Kubernetes Service of namespace svc was built from, or "" when there is not
// exactly one.
func (svc weightedService) service(namespace string) string {
	if svc.Metadata == nil || svc.Metadata.Kubernetes == nil {
		return ""
	}
	found := ""
	for _, src := range svc.Metadata.Kubernetes.Sources {
		if src.Group != "" || src.Kind != "Service" || src.Namespace != namespace {
			continue
		}
		if found != "" && found != src.Name {
			return ""
		}
		found = src.Name
	}
	return found
}

// ServesWeights returns nil when every router pod with an address serves TraefikService
// namespace/name with exactly weights, percent by Kubernetes Service name, and an error that
// wraps ErrNotServing otherwise. A replica serves the weights when it built one enabled
// weighted service from the TraefikService, and each of its children was built from a
// Service of namespace with the weight asked for that Service, a child of weight zero
// included; each child of nonzero weight has a server that is not fenced, at an address of a
// ready endpoint of its Service; and an enabled router of rule routes to the weighted service
// with no other enabled router of the same rule, on a common entry point, ranking as high.
// Every read error fails closed.
//
// Traefik names a child service after the TraefikService, or after a hash of it (safe
// naming), and records the Kubernetes objects each service comes from in its metadata
// (pkg/provider/kubernetes/crd/kubernetes_http.go, buildServicesLB, in v3.8.2): the reader
// goes by the metadata, whatever the names.
func (r Routers) ServesWeights(ctx context.Context, namespace, name, rule, entryPoint string, weights map[string]int64) error {
	ready, err := r.readyEndpoints(ctx, namespace, weights)
	if err != nil {
		return err
	}
	pods, err := r.Kube.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{LabelSelector: r.Selector})
	if err != nil {
		return fmt.Errorf("%w: the router pods cannot be listed: %v", ErrNotServing, err)
	}
	fetch := r.Fetch
	if fetch == nil {
		fetch = r.Rawdata
	}
	read := 0
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed || pod.Status.PodIP == "" {
			continue
		}
		raw, err := fetch(ctx, pod)
		if err != nil {
			return fmt.Errorf("%w: router pod %s/%s did not answer: %v", ErrNotServing, pod.Namespace, pod.Name, err)
		}
		got, err := servedWeights(raw, namespace, name, rule, entryPoint, ready)
		if err != nil {
			return fmt.Errorf("%w: router pod %s/%s: %v", ErrNotServing, pod.Namespace, pod.Name, err)
		}
		if !maps.Equal(got, weights) {
			return fmt.Errorf("%w: router pod %s/%s serves TraefikService %s/%s with weights %v, want %v", ErrNotServing, pod.Namespace, pod.Name, namespace, name, got, weights)
		}
		read++
	}
	if read == 0 {
		return fmt.Errorf("%w: no router pod matching %s in %s has an address to read", ErrNotServing, r.Selector, r.Namespace)
	}
	return nil
}

// readyEndpoints are the addresses of the ready endpoints of each Service of nonzero weight,
// from its EndpointSlices on the API server. A Service of nonzero weight with none fails.
func (r Routers) readyEndpoints(ctx context.Context, namespace string, weights map[string]int64) (map[string]map[string]bool, error) {
	ready := map[string]map[string]bool{}
	for service, weight := range weights {
		if weight <= 0 {
			continue
		}
		slices, err := r.Kube.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{LabelSelector: discoveryv1.LabelServiceName + "=" + service})
		if err != nil {
			return nil, fmt.Errorf("%w: the EndpointSlices of Service %s/%s cannot be listed: %w", ErrNotServing, namespace, service, err)
		}
		ready[service] = map[string]bool{}
		for _, slice := range slices.Items {
			for _, ep := range slice.Endpoints {
				// A nil condition is true for Ready and false for Terminating.
				if (ep.Conditions.Ready != nil && !*ep.Conditions.Ready) || (ep.Conditions.Terminating != nil && *ep.Conditions.Terminating) {
					continue
				}
				for _, address := range ep.Addresses {
					for _, port := range slice.Ports {
						if port.Port != nil {
							ready[service][net.JoinHostPort(address, strconv.Itoa(int(*port.Port)))] = true
						}
					}
				}
			}
		}
		if len(ready[service]) == 0 {
			return nil, fmt.Errorf("%w: Service %s/%s has weight %d and no ready endpoint", ErrNotServing, namespace, service, weight)
		}
	}
	return ready, nil
}

// servedWeights reads, from one replica's runtime configuration, the weights it serves for
// TraefikService namespace/name through a route of rule, by Kubernetes Service name; ready
// are the ready endpoint addresses of each Service of nonzero weight.
func servedWeights(raw []byte, namespace, name, rule, entryPoint string, ready map[string]map[string]bool) (map[string]int64, error) {
	var c struct {
		Routers  map[string]rawRouter       `json:"routers"`
		Services map[string]weightedService `json:"services"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("an unreadable configuration: %v", err)
	}
	var wrr *weightedService
	for key, svc := range c.Services {
		if svc.Weighted == nil || !svc.builtFrom("traefik.io", "TraefikService", namespace, name, "/spec") {
			continue
		}
		if wrr != nil {
			return nil, fmt.Errorf("more than one weighted service built from TraefikService %s/%s (%s among them)", namespace, name, key)
		}
		s := svc
		wrr = &s
	}
	if wrr == nil {
		return nil, fmt.Errorf("no weighted service built from TraefikService %s/%s", namespace, name)
	}
	if wrr.Status == "disabled" {
		return nil, fmt.Errorf("the weighted service of TraefikService %s/%s is disabled", namespace, name)
	}
	if err := carried(c.Routers, *wrr, rule, entryPoint); err != nil {
		return nil, fmt.Errorf("the weighted service of TraefikService %s/%s carries no traffic: %w", namespace, name, err)
	}
	got := map[string]int64{}
	for _, child := range wrr.Weighted.Services {
		svc, ok := c.Services[child.Name]
		if !ok {
			svc, ok = c.Services[child.Name+"@kubernetescrd"]
		}
		if !ok {
			return nil, fmt.Errorf("the weighted service of TraefikService %s/%s names a service %s it did not build", namespace, name, child.Name)
		}
		service := svc.service(namespace)
		if service == "" {
			return nil, fmt.Errorf("service %s of TraefikService %s/%s was not built from one Service of %s", child.Name, namespace, name, namespace)
		}
		if _, dup := got[service]; dup {
			return nil, fmt.Errorf("TraefikService %s/%s weighs Service %s twice", namespace, name, service)
		}
		// Traefik gives a child without a weight the weight 1.
		weight := int64(1)
		if child.Weight != nil {
			weight = *child.Weight
		}
		if weight > 0 && !svc.usable(ready[service]) {
			return nil, fmt.Errorf("the Service %s/%s has weight %d in TraefikService %s/%s and no usable endpoint", namespace, service, weight, namespace, name)
		}
		got[service] = weight
	}
	return got, nil
}
