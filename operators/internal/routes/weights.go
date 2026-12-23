// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ErrNotServing: a router does not serve the weights asked for.
var ErrNotServing = errors.New("routes: a router does not serve the weights")

// weightedService is a service of Traefik's /api/rawdata with what ServesWeights reads: its
// weighted children and the Kubernetes objects it was built from.
type weightedService struct {
	Status   string `json:"status"`
	Weighted *struct {
		Services []struct {
			Name   string `json:"name"`
			Weight *int64 `json:"weight"`
		} `json:"services"`
	} `json:"weighted"`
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
// included. Every read error fails closed.
//
// Traefik names a child service after the TraefikService, or after a hash of it (safe
// naming), and records the Kubernetes objects each service comes from in its metadata
// (pkg/provider/kubernetes/crd/kubernetes_http.go, buildServicesLB, in v3.8.2): the reader
// goes by the metadata, whatever the names.
func (r Routers) ServesWeights(ctx context.Context, namespace, name string, weights map[string]int64) error {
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
		got, err := servedWeights(raw, namespace, name)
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

// servedWeights reads, from one replica's runtime configuration, the weights it serves for
// TraefikService namespace/name, by Kubernetes Service name.
func servedWeights(raw []byte, namespace, name string) (map[string]int64, error) {
	var c struct {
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
		got[service] = weight
	}
	return got, nil
}
