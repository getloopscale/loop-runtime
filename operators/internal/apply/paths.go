// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PathChange moves a route to a new path that cannot share the old one's objects (a port
// change: new Services under their own names, plan section 6.2). The old route keeps serving
// until the new path is verified and the decision to promote it is persisted.
type PathChange struct {
	// Key names the change in the journal, so a new process resumes it.
	Key string
	// Prepare is applied first: the new workload and Services. The route is not touched.
	Prepare []Desired
	// Services are the new Services whose ready endpoints are verified before the promotion.
	Services []string
	// Verify, when set, is a further check of the new path before the promotion.
	Verify func(ctx context.Context) error
	// Route is the route to the new path.
	Route Desired
	// Probe proves the route serves the new path before anything of the old one is removed.
	Probe func(ctx context.Context) error
	// Desired is the whole new release; what the old path had and it does not is pruned
	// after the probe.
	Desired []Desired
	// Kinds are the kinds Prune walks.
	Kinds []schema.GroupVersionKind
}

// Path change steps, kept in the journal.
const (
	pathPromoted = "promoted"
	pathRouted   = "routed"
)

// ErrPathNotReady: the new path has not proven it serves; the old route stays.
var ErrPathNotReady = errors.New("the new path is not ready")

// ChangePath runs a path change, resuming from the step the journal holds.
func (a *Applier) ChangePath(ctx context.Context, pc PathChange) error {
	key := "path." + pc.Key
	step, _, err := a.Journal.Value(ctx, key)
	if err != nil {
		return err
	}
	if step == "" {
		for _, d := range pc.Prepare {
			if _, err := a.Apply(ctx, d); err != nil {
				return fmt.Errorf("path change: prepare %s: %w", RefOf(d.Object), err)
			}
		}
		ns := pc.Route.Object.GetNamespace()
		for _, svc := range pc.Services {
			if err := a.readyEndpoints(ctx, ns, svc); err != nil {
				return err
			}
		}
		if pc.Verify != nil {
			if err := pc.Verify(ctx); err != nil {
				return fmt.Errorf("%w: %v", ErrPathNotReady, err)
			}
		}
		if err := a.Journal.SetValue(ctx, key, pathPromoted); err != nil {
			return err
		}
		step = pathPromoted
	}
	if step == pathPromoted {
		if _, err := a.Apply(ctx, pc.Route); err != nil {
			return fmt.Errorf("path change: route: %w", err)
		}
		if pc.Probe == nil {
			return fmt.Errorf("path change: no probe proves the route serves the new path")
		}
		if err := pc.Probe(ctx); err != nil {
			return fmt.Errorf("path change: the route does not serve the new path yet: %w", err)
		}
		if err := a.Journal.SetValue(ctx, key, pathRouted); err != nil {
			return err
		}
	}
	if _, err := a.Prune(ctx, pc.Route.Object.GetNamespace(), pc.Kinds, pc.Desired, nil); err != nil {
		return err
	}
	return a.Journal.SetValue(ctx, key, "")
}

// readyEndpoints checks that a Service has ready endpoints on the port it targets.
func (a *Applier) readyEndpoints(ctx context.Context, ns, name string) error {
	svc := &corev1.Service{}
	if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, svc); err != nil {
		return fmt.Errorf("%w: Service %s: %v", ErrPathNotReady, name, err)
	}
	targets := map[int32]bool{}
	for _, p := range svc.Spec.Ports {
		targets[p.TargetPort.IntVal] = true
	}
	slices := &discoveryv1.EndpointSliceList{}
	if err := a.Reader.List(ctx, slices, client.InNamespace(ns), client.MatchingLabels{discoveryv1.LabelServiceName: name}); err != nil {
		return fmt.Errorf("endpoints of %s: %w", name, err)
	}
	for _, slice := range slices.Items {
		onPort := false
		for _, p := range slice.Ports {
			if p.Port != nil && targets[*p.Port] {
				onPort = true
			}
		}
		if !onPort {
			continue
		}
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready != nil && *ep.Conditions.Ready {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: Service %s has no ready endpoint on %v", ErrPathNotReady, name, targets)
}
