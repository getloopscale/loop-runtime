// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"encoding/json"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// Group is the API group of Traefik's routing resources.
const Group = "traefik.io"

// The routing resources whose objects reference Services: an IngressRoute by its routes, a
// TraefikService by its weighted, mirroring, failover and highest random weight services, a
// Middleware by the service of its errors page.
const (
	resourceIngressRoutes   = "ingressroutes"
	resourceTraefikServices = "traefikservices"
	resourceMiddlewares     = "middlewares"
)

// kindTraefikService is the kind of a reference to a TraefikService.
const kindTraefikService = "TraefikService"

// reference is one reference of a routing object to a service: a Kubernetes Service, or a
// TraefikService that leads to others.
type reference struct {
	barrier.ServiceRef
	// traefikService: the reference names a TraefikService, not a Kubernetes Service.
	traefikService bool
}

// references reads the references of a routing object of resource, resolved against the
// object's namespace. An object of another resource has none.
func references(resource string, obj *unstructured.Unstructured) ([]reference, error) {
	namespace := obj.GetNamespace()
	var refs []any
	switch resource {
	case resourceIngressRoutes:
		list, _, err := unstructured.NestedSlice(obj.Object, "spec", "routes")
		if err != nil {
			return nil, err
		}
		for _, route := range list {
			m, ok := route.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("a route of IngressRoute %s/%s is not an object", namespace, obj.GetName())
			}
			services, _, err := unstructured.NestedSlice(m, "services")
			if err != nil {
				return nil, err
			}
			refs = append(refs, services...)
		}
	case resourceTraefikServices:
		for _, path := range [][]string{{"spec", "weighted", "services"}, {"spec", "highestRandomWeight", "services"}} {
			list, _, err := unstructured.NestedSlice(obj.Object, path...)
			if err != nil {
				return nil, err
			}
			refs = append(refs, list...)
		}
		if m, ok, err := unstructured.NestedMap(obj.Object, "spec", "mirroring"); err != nil {
			return nil, err
		} else if ok {
			refs = append(refs, m)
			mirrors, _, err := unstructured.NestedSlice(m, "mirrors")
			if err != nil {
				return nil, err
			}
			refs = append(refs, mirrors...)
		}
		for _, field := range []string{"service", "fallback"} {
			if m, ok, err := unstructured.NestedMap(obj.Object, "spec", "failover", field); err != nil {
				return nil, err
			} else if ok {
				refs = append(refs, m)
			}
		}
	case resourceMiddlewares:
		// The error pages and the tap destinations of a request and of its response.
		for _, path := range [][]string{{"spec", "errors", "service"}, {"spec", "tap", "request", "service"}, {"spec", "tap", "response", "service"}} {
			if m, ok, err := unstructured.NestedMap(obj.Object, path...); err != nil {
				return nil, err
			} else if ok {
				refs = append(refs, m)
			}
		}
	default:
		return nil, nil
	}
	out := make([]reference, 0, len(refs))
	for _, ref := range refs {
		m, ok := ref.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("a service reference of %s %s/%s is not an object", resource, namespace, obj.GetName())
		}
		out = append(out, readReference(m, namespace))
	}
	return out, nil
}

// readReference reads a service reference of a routing object of namespace parent.
func readReference(ref map[string]any, parent string) reference {
	name, _, _ := unstructured.NestedString(ref, "name")
	kind, _, _ := unstructured.NestedString(ref, "kind")
	namespace, _, _ := unstructured.NestedString(ref, "namespace")
	if namespace == "" {
		namespace = parent
	}
	r := reference{traefikService: kind == kindTraefikService}
	if i := strings.LastIndex(name, "@"); i >= 0 {
		// name@provider names another provider's service; its namespace is part of a name
		// the reader cannot split.
		r.ServiceRef = barrier.ServiceRef{Name: name[:i], Provider: name[i+1:]}
		return r
	}
	r.ServiceRef = barrier.ServiceRef{Namespace: namespace, Name: name}
	return r
}

// References reads the Services an object written to resource routes to, for the barrier
// (barrier.WebhookConfig.References): every reference of a routing object, a reference to a
// TraefikService included, since the barrier cannot resolve it. A reference to a
// TraefikService is returned as a ServiceRef of its namespace and name with Provider
// "TraefikService", so that it is never taken for a Service. Objects of other resources route
// to nothing.
func References(resource metav1.GroupVersionResource, object []byte) ([]barrier.ServiceRef, error) {
	if resource.Group != Group {
		return nil, nil
	}
	obj := &unstructured.Unstructured{}
	if err := json.Unmarshal(object, &obj.Object); err != nil {
		return nil, fmt.Errorf("the object is not readable: %w", err)
	}
	refs, err := references(resource.Resource, obj)
	if err != nil {
		return nil, err
	}
	out := make([]barrier.ServiceRef, 0, len(refs))
	for _, r := range refs {
		ref := r.ServiceRef
		if r.traefikService && ref.Provider == "" {
			ref.Provider = kindTraefikService
		}
		out = append(out, ref)
	}
	return out, nil
}
