// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ServesService returns nil when every router pod with an address routes rule on entryPoint
// to Service namespace/service, and an error that wraps ErrNotServing otherwise. A replica
// routes it there when an enabled router of rule on entryPoint, outranked by no other enabled
// router of the same rule there, uses an enabled service built from that Service alone. A
// Service with a selector also needs a server that is not fenced at an address of one of its
// ready endpoints; an ExternalName Service (the interceptor's) has no endpoints, and Traefik
// sends its requests to the name. Every read error fails closed.
func (r Routers) ServesService(ctx context.Context, namespace, rule, entryPoint, service string) error {
	svc, err := r.Kube.CoreV1().Services(namespace).Get(ctx, service, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("%w: Service %s/%s cannot be read: %v", ErrNotServing, namespace, service, err)
	}
	var ready map[string]bool
	if svc.Spec.Type != corev1.ServiceTypeExternalName {
		endpoints, err := r.readyEndpoints(ctx, namespace, map[string]int64{service: 1})
		if err != nil {
			return err
		}
		ready = endpoints[service]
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
		if err := routedTo(raw, namespace, rule, entryPoint, service, ready); err != nil {
			return fmt.Errorf("%w: router pod %s/%s: %v", ErrNotServing, pod.Namespace, pod.Name, err)
		}
		read++
	}
	if read == 0 {
		return fmt.Errorf("%w: no router pod matching %s in %s has an address to read", ErrNotServing, r.Selector, r.Namespace)
	}
	return nil
}

// routedTo reads, from one replica's runtime configuration, whether its route of rule on
// entryPoint leads to Service namespace/service. ready are the Service's ready endpoint
// addresses, nil for an ExternalName Service.
func routedTo(raw []byte, namespace, rule, entryPoint, service string, ready map[string]bool) error {
	var c struct {
		Routers  map[string]rawRouter       `json:"routers"`
		Services map[string]weightedService `json:"services"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("an unreadable configuration: %v", err)
	}
	var winner string
	for name, rt := range c.Routers {
		if rt.Status != "enabled" || rt.Rule != rule || !slices.Contains(rt.Using, entryPoint) {
			continue
		}
		if winner == "" || rt.rank() > c.Routers[winner].rank() {
			winner = name
		} else if rt.rank() == c.Routers[winner].rank() {
			return fmt.Errorf("routers %s and %s of rule %s rank the same on entry point %s", winner, name, rule, entryPoint)
		}
	}
	if winner == "" {
		return fmt.Errorf("no enabled router of rule %s on entry point %s", rule, entryPoint)
	}
	key := c.Routers[winner].Service
	svc, ok := c.Services[key]
	if !ok {
		svc, ok = c.Services[key+"@kubernetescrd"]
	}
	if !ok {
		return fmt.Errorf("router %s uses a service %s it did not build", winner, key)
	}
	if svc.Status == "disabled" {
		return fmt.Errorf("router %s uses service %s, which is disabled", winner, key)
	}
	if got := svc.service(namespace); got != service {
		return fmt.Errorf("router %s of rule %s leads to Service %q of %s, want %s", winner, rule, got, namespace, service)
	}
	if ready != nil && !svc.usable(ready) {
		return fmt.Errorf("router %s leads to Service %s/%s, and no server of it is a ready endpoint", winner, namespace, service)
	}
	return nil
}
