// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package routes tells whether the routers of a cell still route to a root.
//
// Every router replica (a Traefik pod) installs the configuration on its own, so a root the
// desired routes no longer name may still be installed on a replica whose provider lags. A root
// is drained of routes only when no desired route names it and every replica has installed the
// desired routes and nothing that names the root.
package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// ErrRouted: a desired route or a router replica still routes to the root.
var ErrRouted = errors.New("the root is still routed")

// Routers reads the routes of one cell: the desired ones, from the Traefik objects of the
// roots' namespace, and the installed ones, from the API of every router replica.
type Routers struct {
	// Kube lists the router pods and reaches their API through the pods/proxy subresource.
	Kube kubernetes.Interface
	// Dynamic reads the IngressRoutes and TraefikServices of the roots' namespace.
	Dynamic dynamic.Interface
	// Namespace and Selector find the router pods.
	Namespace string
	Selector  string
	// Port is the router's API port (Traefik's internal entry point).
	Port string
	// Fetch reads the runtime configuration of a router pod; nil reads /api/rawdata through
	// the pods/proxy subresource.
	Fetch func(ctx context.Context, pod corev1.Pod) ([]byte, error)
}

var (
	ingressRoutes   = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutes"}
	traefikServices = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "traefikservices"}
)

// Drained returns nil when no route reaches root, a root of the roots' namespace, and an error
// that wraps ErrRouted otherwise. A root that is not a core Service is never routed.
//
// The proof is, in this order: no IngressRoute or TraefikService of namespace names the root;
// then every router pod that has an address answers, has installed every service the desired
// IngressRoutes name, and installs no service or router that names the root. The second part
// fails closed: a replica that has not installed the desired routes, or whose names the reader
// does not recognize (another naming scheme), proves nothing about the root.
func (r Routers) Drained(ctx context.Context, namespace string, root roots.Root) error {
	if root.Group != "" || root.Resource != "services" {
		return nil
	}
	svc, err := r.Kube.CoreV1().Services(namespace).Get(ctx, root.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("%w: the Service of %s cannot be read, so its routes cannot be told: %v", ErrRouted, root.Name, err)
	}
	rootNames := map[string]bool{normalize(namespace + "-" + root.Name): true}
	for _, p := range svc.Spec.Ports {
		rootNames[normalize(namespace+"-"+root.Name+"-"+strconv.Itoa(int(p.Port)))] = true
		if p.Name != "" {
			rootNames[normalize(namespace+"-"+root.Name+"-"+p.Name)] = true
		}
	}
	desired, err := r.desired(ctx, namespace, root.Name)
	if err != nil {
		return err
	}
	pods, err := r.Kube.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{LabelSelector: r.Selector})
	if err != nil {
		return fmt.Errorf("%w: the router pods cannot be listed: %v", ErrRouted, err)
	}
	if len(pods.Items) == 0 {
		return fmt.Errorf("%w: no router pod matches %s in %s", ErrRouted, r.Selector, r.Namespace)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		// A pod without an address has loaded no configuration and serves nothing; it will
		// load the desired routes, which name no root being retired.
		if pod.Status.PodIP == "" {
			continue
		}
		if err := r.replicaDrained(ctx, pod, root.Name, rootNames, desired); err != nil {
			return err
		}
	}
	return nil
}

// desired returns the Traefik names of the services the IngressRoutes of namespace route to,
// or an error wrapping ErrRouted when an IngressRoute or a TraefikService of any namespace
// names the root: the cell's Traefik follows references across namespaces.
func (r Routers) desired(ctx context.Context, namespace, root string) (map[string]bool, error) {
	names := map[string]bool{}
	routesList, err := r.Dynamic.Resource(ingressRoutes).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: the IngressRoutes cannot be listed: %v", ErrRouted, err)
	}
	for _, ir := range routesList.Items {
		parent := ir.GetNamespace()
		list, _, _ := unstructured.NestedSlice(ir.Object, "spec", "routes")
		for _, route := range list {
			m, _ := route.(map[string]any)
			services, _, _ := unstructured.NestedSlice(m, "services")
			for _, ref := range services {
				ref, _ := ref.(map[string]any)
				name, kind, ns, port := reference(ref, parent)
				if kind != "TraefikService" && ns == namespace && name == root {
					return nil, fmt.Errorf("%w: IngressRoute %s/%s routes to %s", ErrRouted, parent, ir.GetName(), root)
				}
				// Only the roots' namespace's routes are required installed: a broken route
				// of another namespace does not hold this namespace's retirements.
				if parent != namespace {
					continue
				}
				if kind == "TraefikService" {
					names[normalize(ns+"-"+name)] = true
					continue
				}
				if port == "" {
					names[normalize(ns+"-"+name)] = true
				} else {
					names[normalize(ns+"-"+name+"-"+port)] = true
				}
			}
		}
	}
	weighted, err := r.Dynamic.Resource(traefikServices).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: the TraefikServices cannot be listed: %v", ErrRouted, err)
	}
	for _, ts := range weighted.Items {
		var refs []any
		w, _, _ := unstructured.NestedSlice(ts.Object, "spec", "weighted", "services")
		refs = append(refs, w...)
		if m, ok, _ := unstructured.NestedMap(ts.Object, "spec", "mirroring"); ok {
			refs = append(refs, m)
			mirrors, _, _ := unstructured.NestedSlice(m, "mirrors")
			refs = append(refs, mirrors...)
		}
		for _, ref := range refs {
			ref, _ := ref.(map[string]any)
			name, kind, ns, _ := reference(ref, ts.GetNamespace())
			if kind != "TraefikService" && ns == namespace && name == root {
				return nil, fmt.Errorf("%w: TraefikService %s/%s routes to %s", ErrRouted, ts.GetNamespace(), ts.GetName(), root)
			}
		}
	}
	return names, nil
}

// reference reads a Traefik service reference: its name, kind, namespace (the parent's when
// unset) and port, as Traefik prints it in a service name.
func reference(ref map[string]any, parent string) (name, kind, namespace, port string) {
	name, _, _ = unstructured.NestedString(ref, "name")
	kind, _, _ = unstructured.NestedString(ref, "kind")
	namespace, _, _ = unstructured.NestedString(ref, "namespace")
	if namespace == "" {
		namespace = parent
	}
	switch p := ref["port"].(type) {
	case string:
		port = p
	case int64:
		port = strconv.FormatInt(p, 10)
	case float64:
		port = strconv.FormatInt(int64(p), 10)
	}
	return name, kind, namespace, port
}

// runtimeConfiguration is the part of Traefik's /api/rawdata the reader needs.
type runtimeConfiguration struct {
	Routers map[string]struct {
		Service string `json:"service"`
	} `json:"routers"`
	Services map[string]struct {
		Status   string `json:"status"`
		Weighted *struct {
			Services []struct {
				Name string `json:"name"`
			} `json:"services"`
		} `json:"weighted"`
	} `json:"services"`
}

// replicaDrained reads one router pod's runtime configuration and requires the desired services
// in it and nothing that names the root.
func (r Routers) replicaDrained(ctx context.Context, pod corev1.Pod, root string, rootNames, desired map[string]bool) error {
	fetch := r.Fetch
	if fetch == nil {
		fetch = r.rawdata
	}
	raw, err := fetch(ctx, pod)
	if err != nil {
		return fmt.Errorf("%w: router pod %s/%s did not answer: %v", ErrRouted, pod.Namespace, pod.Name, err)
	}
	var rc runtimeConfiguration
	if err := json.Unmarshal(raw, &rc); err != nil {
		return fmt.Errorf("%w: router pod %s/%s answered an unreadable configuration: %v", ErrRouted, pod.Namespace, pod.Name, err)
	}
	installed := map[string]bool{}
	for key, svc := range rc.Services {
		name := local(key)
		if rootNames[name] {
			return fmt.Errorf("%w: router pod %s/%s installs %s (service %s)", ErrRouted, pod.Namespace, pod.Name, root, key)
		}
		if svc.Weighted != nil {
			for _, child := range svc.Weighted.Services {
				if rootNames[local(child.Name)] {
					return fmt.Errorf("%w: router pod %s/%s installs %s (in service %s)", ErrRouted, pod.Namespace, pod.Name, root, key)
				}
			}
		}
		if svc.Status != "disabled" {
			installed[name] = true
		}
	}
	for key, router := range rc.Routers {
		if rootNames[local(router.Service)] {
			return fmt.Errorf("%w: router pod %s/%s installs %s (router %s)", ErrRouted, pod.Namespace, pod.Name, root, key)
		}
	}
	for name := range desired {
		if !installed[name] {
			return fmt.Errorf("%w: router pod %s/%s has not installed the desired service %s", ErrRouted, pod.Namespace, pod.Name, name)
		}
	}
	return nil
}

// rawdata reads a router pod's runtime configuration through the pods/proxy subresource.
func (r Routers) rawdata(ctx context.Context, pod corev1.Pod) ([]byte, error) {
	return r.Kube.CoreV1().Pods(pod.Namespace).ProxyGet("http", pod.Name, r.Port, "/api/rawdata", nil).DoRaw(ctx)
}

// local strips the provider from a Traefik name (name@provider).
func local(name string) string {
	if i := strings.LastIndex(name, "@"); i >= 0 {
		return name[:i]
	}
	return name
}

// normalize is Traefik's provider.Normalize: every run of characters that are neither letters
// nor digits becomes one dash. Traefik names a Service reference of the Kubernetes CRD provider
// normalize(namespace-name-port), or normalize(namespace-name) without a port; with its
// safeNaming option it hashes them instead, which the desired services' check then refuses.
func normalize(name string) string {
	return strings.Join(strings.FieldsFunc(name, func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsNumber(c)
	}), "-")
}
