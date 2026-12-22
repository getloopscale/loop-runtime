// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package exclusion

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

var (
	// ErrIncompleteListing: some namespaced resource could not be discovered or listed.
	ErrIncompleteListing = errors.New("the listing of the namespace is incomplete")
	// ErrNotAbsent: a namespace still holds objects, is not terminating, or is not on record.
	ErrNotAbsent = errors.New("the environment's namespaces are not empty")
)

// Verifier proves that the namespaces of an environment are empty.
type Verifier struct {
	Client    client.Client
	Discovery discovery.DiscoveryInterface
	Dynamic   dynamic.Interface
}

// Finish marks an environment deleted once it is drained and its namespaces are proven
// empty. The namespaces are the ones on the environment's record; a namespace labeled for
// the environment that the record does not name refuses the end. The verification starts
// only after the drain: from then on no write of the operator can land.
func (v *Verifier) Finish(ctx context.Context, writes *barrier.Store, environment string) error {
	r, err := writes.Get(ctx, environment)
	if err != nil {
		return err
	}
	if !r.Drained() {
		return fmt.Errorf("%w: %s is %s with %d pending", barrier.ErrNotDrained, environment, r.Phase, len(r.Pending))
	}
	if len(r.Namespaces) == 0 {
		return fmt.Errorf("%w: the record of %s names no namespace", ErrNotAbsent, environment)
	}
	labeled := &corev1.NamespaceList{}
	if err := v.Client.List(ctx, labeled, client.MatchingLabels{ExclusiveLabel: environment}); err != nil {
		return fmt.Errorf("list the namespaces of %s: %w", environment, err)
	}
	for _, ns := range labeled.Items {
		if !slices.Contains(r.Namespaces, ns.Name) {
			return fmt.Errorf("%w: namespace %s is labeled for %s but not on its record", ErrNotAbsent, ns.Name, environment)
		}
	}
	recorded := make([]schema.GroupVersionResource, 0, len(r.Resources))
	for _, res := range r.Resources {
		recorded = append(recorded, schema.GroupVersionResource{Group: res.Group, Version: res.Version, Resource: res.Resource})
	}
	if err := v.VerifyAbsence(ctx, recorded, r.Namespaces...); err != nil {
		return err
	}
	return writes.MarkDeleted(ctx, environment)
}

// VerifyAbsence returns nil only if every namespace is gone or terminating, and a complete
// listing of each finds nothing: every namespaced resource the API discovers, and every
// resource in recorded (the ones the operator wrote to, at the version it wrote through). A
// terminating namespace takes no new object; a gone one may still hold objects if it was
// finalized by force, so it is listed too.
func (v *Verifier) VerifyAbsence(ctx context.Context, recorded []schema.GroupVersionResource, namespaces ...string) error {
	resources, err := v.resources(recorded)
	if err != nil {
		return err
	}
	for _, name := range namespaces {
		ns := &corev1.Namespace{}
		err := v.Client.Get(ctx, client.ObjectKey{Name: name}, ns)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("read namespace %s: %w", name, err)
		case ns.Status.Phase != corev1.NamespaceTerminating:
			return fmt.Errorf("%w: namespace %s is %s", ErrNotAbsent, name, ns.Status.Phase)
		}
		objects, err := v.list(ctx, resources, name)
		if err != nil {
			return err
		}
		if len(objects) > 0 {
			var remaining []string
			for _, o := range objects {
				remaining = append(remaining, o.resource+"/"+o.GetName())
			}
			sort.Strings(remaining)
			return fmt.Errorf("%w: namespace %s holds %s", ErrNotAbsent, name, strings.Join(remaining, ", "))
		}
	}
	return nil
}

// Owned lists the objects of a namespace that name owner in their owner references, from a
// complete listing of the namespace.
func (v *Verifier) Owned(ctx context.Context, namespace string, owner types.UID) ([]string, error) {
	resources, err := v.resources(nil)
	if err != nil {
		return nil, err
	}
	objects, err := v.list(ctx, resources, namespace)
	if err != nil {
		return nil, err
	}
	var owned []string
	for _, o := range objects {
		for _, ref := range o.GetOwnerReferences() {
			if ref.UID == owner {
				owned = append(owned, o.resource+"/"+o.GetName())
			}
		}
	}
	sort.Strings(owned)
	return owned, nil
}

type listed struct {
	unstructured.Unstructured
	resource string
}

// list lists every resource in a namespace. Any failure, or a listing cut into pages, makes
// the listing incomplete.
func (v *Verifier) list(ctx context.Context, resources []schema.GroupVersionResource, namespace string) ([]listed, error) {
	var out []listed
	for _, gvr := range resources {
		list, err := v.Dynamic.Resource(gvr).Namespace(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("%w: list %s in %s: %w", ErrIncompleteListing, gvr, namespace, err)
		}
		if list.GetContinue() != "" {
			return nil, fmt.Errorf("%w: the listing of %s in %s came in pages", ErrIncompleteListing, gvr, namespace)
		}
		for _, item := range list.Items {
			out = append(out, listed{Unstructured: item, resource: gvr.Resource})
		}
	}
	return out, nil
}

// resources returns every namespaced resource the API serves that can be listed, in its
// preferred version, and the recorded ones. A group that fails discovery, or a discovery
// without the core group, makes the answer incomplete.
func (v *Verifier) resources(recorded []schema.GroupVersionResource) ([]schema.GroupVersionResource, error) {
	lists, err := v.Discovery.ServerPreferredNamespacedResources()
	if discovery.IsGroupDiscoveryFailedError(err) {
		return nil, fmt.Errorf("%w: %w", ErrIncompleteListing, err)
	}
	if err != nil {
		return nil, fmt.Errorf("discover the namespaced resources: %w", err)
	}
	out := append([]schema.GroupVersionResource{}, recorded...)
	core := false
	for _, l := range lists {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil {
			return nil, fmt.Errorf("discovery returned group version %q: %w", l.GroupVersion, err)
		}
		core = core || gv.Group == ""
		for _, r := range l.APIResources {
			if strings.Contains(r.Name, "/") || !slices.Contains(r.Verbs, "list") {
				continue
			}
			if gvr := gv.WithResource(r.Name); !slices.Contains(out, gvr) {
				out = append(out, gvr)
			}
		}
	}
	if !core {
		return nil, fmt.Errorf("%w: discovery returned no core resource", ErrIncompleteListing)
	}
	return out, nil
}
