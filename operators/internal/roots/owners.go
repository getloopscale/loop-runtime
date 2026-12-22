// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package roots

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// LiveOwners is the barrier's admission check of the roots (barrier.Store.Admissible): a
// write that names a root among its owners, the Secret cert-manager writes for a Certificate
// root among them, is admitted only while that root is Preparing or Retained. Once a root is
// Retiring, nothing new hangs from it, so its deletion cannot leave a dependent behind.
func LiveOwners(b barrier.Record, a barrier.Attempt) error {
	if len(a.Owners) == 0 {
		return nil
	}
	// An environment whose roots were never opened has no root that could be retiring.
	if _, ok := b.Extra[keyRoots]; !ok {
		return nil
	}
	r, err := get(b)
	if err != nil {
		return err
	}
	for _, root := range r.Roots {
		if root.State == StatePreparing || root.State == StateRetained {
			continue
		}
		for _, ref := range a.Owners {
			if owns(r.Namespace, root, a.Namespace, ref) {
				return fmt.Errorf("%w: %s %s/%s names %s, which is %s", ErrOwnerNotLive, a.Verb, a.Namespace, a.Name, root.Name, root.State)
			}
		}
	}
	return nil
}

// LiveRoutes is the barrier's admission check of the routes (barrier.Store.Admissible): a
// write of a route is admitted only when every Service it leads to is of its own namespace and
// is not a root that is retiring or gone. Once a root is Retiring, no route to it can land, so
// a decision that it is drained stays true until its deletion. The PlatformServices are
// admitted. Any other reference the check cannot resolve to a Service of the namespace (another namespace's TraefikService, another
// provider's service by name) is refused; Traefik's own services (name@internal) and the
// TraefikServices of the namespace, whose objects are routes checked at their own writes,
// are not Services.
func LiveRoutes(b barrier.Record, a barrier.Attempt) error {
	if len(a.Routes) == 0 {
		return nil
	}
	var r Record
	if _, ok := b.Extra[keyRoots]; ok {
		var err error
		if r, err = get(b); err != nil {
			return err
		}
	}
	for _, ref := range a.Routes {
		switch ref.Provider {
		case "":
		case "internal":
			continue
		case kindTraefikService:
			if ref.Namespace != a.Namespace {
				return fmt.Errorf("%w: %s %s/%s leads to TraefikService %s/%s, outside its namespace", ErrRouteNotLive, a.Verb, a.Namespace, a.Name, ref.Namespace, ref.Name)
			}
			continue
		default:
			return fmt.Errorf("%w: %s %s/%s names service %s@%s, which cannot be told apart from a root", ErrRouteNotLive, a.Verb, a.Namespace, a.Name, ref.Name, ref.Provider)
		}
		if PlatformServices[ref] {
			continue
		}
		if ref.Namespace != a.Namespace {
			return fmt.Errorf("%w: %s %s/%s leads to Service %s/%s, outside its namespace", ErrRouteNotLive, a.Verb, a.Namespace, a.Name, ref.Namespace, ref.Name)
		}
		root, ok := r.Roots[ref.Name]
		if !ok || a.Namespace != r.Namespace || root.Group != "" || root.Resource != "services" {
			continue
		}
		if root.State != StatePreparing && root.State != StateRetained {
			return fmt.Errorf("%w: %s %s/%s leads to %s, which is %s", ErrRouteNotLive, a.Verb, a.Namespace, a.Name, root.Name, root.State)
		}
	}
	return nil
}

// Admissible is every admission check of the roots: LiveOwners and LiveRoutes.
func Admissible(b barrier.Record, a barrier.Attempt) error {
	if err := LiveOwners(b, a); err != nil {
		return err
	}
	return LiveRoutes(b, a)
}

// PlatformServices are the Services of the platform that the routes of every environment may
// lead to. None is a root: the roots of an environment are Services of its own namespace. The
// scale-to-zero interceptor is the one the renderer routes to
// (api/internal/manifests/renderer_ingress.go); it proxies to the environment's stable
// Service, which is never retired.
var PlatformServices = map[barrier.ServiceRef]bool{
	{Namespace: "keda", Name: "keda-add-ons-http-interceptor-proxy"}: true,
}

// kindTraefikService marks a route's reference to a TraefikService (routes.References).
const kindTraefikService = "TraefikService"

// owns reports whether the owner reference of a dependent in namespace names root, which
// lives in rootNamespace. An owner reference names an object of the dependent's namespace.
// Once the root's UID is on record, only that UID names it: an object of the same name with
// another UID is another object. Before that, its group and name do, and a reference whose
// API version does not parse is taken to name it.
func owns(rootNamespace string, root Root, namespace string, ref barrier.OwnerRef) bool {
	if namespace != rootNamespace {
		return false
	}
	if root.UID != "" {
		return ref.UID == root.UID
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err != nil || gv.Group == root.Group && ref.Name == root.Name
}

// dependentPending returns a pending write that names root, of the roots' namespace, among
// its owners, if any.
func dependentPending(b barrier.Record, namespace string, root Root) (barrier.Attempt, bool) {
	for _, id := range b.PendingIDs() {
		a := b.Pending[id]
		for _, ref := range a.Owners {
			if owns(namespace, root, a.Namespace, ref) {
				return a, true
			}
		}
	}
	return barrier.Attempt{}, false
}
