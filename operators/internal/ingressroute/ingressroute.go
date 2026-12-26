// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package ingressroute moves an app's Traefik IngressRoute between the Services its routes lead
// to (the app's own, the HTTP add-on's interceptor, the paused responder) and tells when every
// router serves where it leads.
package ingressroute

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// GVK is Traefik's IngressRoute.
var GVK = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRoute"}

// Routers tells what every router of the cell serves.
type Routers interface {
	// ServesService returns nil when every router routes rule on entryPoint to Service
	// namespace/service through an enabled route that wins over the others of that rule.
	ServesService(ctx context.Context, namespace, rule, entryPoint, service string) error
}

// Read reads the IngressRoute namespace/name from the API server.
func Read(ctx context.Context, reader client.Reader, namespace, name string) (*unstructured.Unstructured, error) {
	ingress := &unstructured.Unstructured{}
	ingress.SetGroupVersionKind(GVK)
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, ingress); err != nil {
		return nil, fmt.Errorf("read IngressRoute %s/%s: %w", namespace, name, err)
	}
	return ingress, nil
}

// Rules are the match rules of the IngressRoute's routes.
func Rules(ingress *unstructured.Unstructured) ([]string, error) {
	routes, _, err := unstructured.NestedSlice(ingress.Object, "spec", "routes")
	if err != nil || len(routes) == 0 {
		return nil, fmt.Errorf("IngressRoute %s/%s has no routes: %v", ingress.GetNamespace(), ingress.GetName(), err)
	}
	out := make([]string, 0, len(routes))
	for _, r := range routes {
		match, _ := r.(map[string]any)["match"].(string)
		out = append(out, match)
	}
	return out, nil
}

// LeadsTo tells whether every route of the IngressRoute sends to Service service alone.
func LeadsTo(ingress *unstructured.Unstructured, service string) bool {
	routes, _, _ := unstructured.NestedSlice(ingress.Object, "spec", "routes")
	for _, r := range routes {
		services, _ := r.(map[string]any)["services"].([]any)
		if len(services) != 1 {
			return false
		}
		if name, _ := services[0].(map[string]any)["name"].(string); name != service {
			return false
		}
	}
	return len(routes) > 0
}

// RouteTo writes the IngressRoute with every route sent to service, on the port it had,
// conditional on the resourceVersion read: a write decided on an older read conflicts.
func RouteTo(ctx context.Context, w *barrier.Writer, ingress *unstructured.Unstructured, service string) error {
	next := ingress.DeepCopy()
	routes, _, _ := unstructured.NestedSlice(next.Object, "spec", "routes")
	for _, r := range routes {
		route := r.(map[string]any)
		port := int64(8080)
		if services, _ := route["services"].([]any); len(services) > 0 {
			if p, ok := services[0].(map[string]any)["port"].(int64); ok {
				port = p
			}
		}
		route["services"] = []any{map[string]any{"name": service, "port": port}}
	}
	if err := unstructured.SetNestedSlice(next.Object, routes, "spec", "routes"); err != nil {
		return err
	}
	_, err := w.Update(ctx, next)
	return err
}

// Served returns nil when every router routes every rule of the IngressRoute, on entryPoint,
// to service.
func Served(ctx context.Context, routers Routers, ingress *unstructured.Unstructured, entryPoint, service string) error {
	rs, err := Rules(ingress)
	if err != nil {
		return err
	}
	for _, rule := range rs {
		if err := routers.ServesService(ctx, ingress.GetNamespace(), rule, entryPoint, service); err != nil {
			return err
		}
	}
	return nil
}
