// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package exclusion

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

var (
	// ErrIncompleteListing: some namespaced resource could not be discovered or listed.
	ErrIncompleteListing = errors.New("the listing of the namespace is incomplete")
	// ErrNotAbsent: a namespace still holds objects, or is not terminating.
	ErrNotAbsent = errors.New("the environment's namespaces are not empty")
)

// Verifier proves that the namespaces of an environment are empty.
type Verifier struct {
	Client    client.Client
	Discovery discovery.DiscoveryInterface
	Dynamic   dynamic.Interface
}

// VerifyAbsence returns nil only if every namespace is gone, or terminating with every
// namespaced resource listed in it and found empty. A terminating namespace takes no new
// object, so an empty complete listing of it stays empty.
func (v *Verifier) VerifyAbsence(ctx context.Context, namespaces ...string) error {
	var resources []schema.GroupVersionResource
	for _, name := range namespaces {
		ns := &corev1.Namespace{}
		err := v.Client.Get(ctx, client.ObjectKey{Name: name}, ns)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read namespace %s: %w", name, err)
		}
		if ns.Status.Phase != corev1.NamespaceTerminating {
			return fmt.Errorf("%w: namespace %s is %s", ErrNotAbsent, name, ns.Status.Phase)
		}
		if resources == nil {
			if resources, err = v.namespaced(); err != nil {
				return err
			}
		}
		var remaining []string
		for _, gvr := range resources {
			list, err := v.Dynamic.Resource(gvr).Namespace(name).List(ctx, metav1.ListOptions{})
			if err != nil {
				return fmt.Errorf("%w: list %s in %s: %w", ErrIncompleteListing, gvr, name, err)
			}
			for _, item := range list.Items {
				remaining = append(remaining, gvr.Resource+"/"+item.GetName())
			}
		}
		if len(remaining) > 0 {
			sort.Strings(remaining)
			return fmt.Errorf("%w: namespace %s holds %s", ErrNotAbsent, name, strings.Join(remaining, ", "))
		}
	}
	return nil
}

// namespaced returns every namespaced resource the API serves that can be listed, in its
// preferred version. A group that fails discovery makes the answer incomplete.
func (v *Verifier) namespaced() ([]schema.GroupVersionResource, error) {
	lists, err := v.Discovery.ServerPreferredNamespacedResources()
	if discovery.IsGroupDiscoveryFailedError(err) {
		return nil, fmt.Errorf("%w: %w", ErrIncompleteListing, err)
	}
	if err != nil {
		return nil, fmt.Errorf("discover the namespaced resources: %w", err)
	}
	var out []schema.GroupVersionResource
	for _, l := range lists {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		if err != nil {
			return nil, fmt.Errorf("discovery returned group version %q: %w", l.GroupVersion, err)
		}
		for _, r := range l.APIResources {
			if strings.Contains(r.Name, "/") || !hasVerb(r, "list") {
				continue
			}
			out = append(out, gv.WithResource(r.Name))
		}
	}
	return out, nil
}

func hasVerb(r metav1.APIResource, verb string) bool {
	for _, v := range r.Verbs {
		if v == verb {
			return true
		}
	}
	return false
}

// Finish marks a drained environment deleted once its namespaces are proven empty.
func (v *Verifier) Finish(ctx context.Context, writes *barrier.Store, environment string, namespaces ...string) error {
	if err := v.VerifyAbsence(ctx, namespaces...); err != nil {
		return err
	}
	return writes.MarkDeleted(ctx, environment)
}
