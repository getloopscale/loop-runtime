// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"fmt"

	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WeightedRoute is the traffic path of one server with a canary: the route, the weighted
// TraefikService Argo Rollouts drives, and the stable Service the route can fall back to.
type WeightedRoute struct {
	// Rollout is the canary Rollout.
	Rollout ObjectRef
	// Weighted is the TraefikService as bootstrapped: stable 100, canary 0.
	Weighted Desired
	// Route is the IngressRoute pointing at the TraefikService.
	Route Desired
	// Fallback is the IngressRoute pointing straight at the stable Service.
	Fallback Desired
	// StableService names the stable Service of the Rollout.
	StableService string
}

// RecoveryStep names what RecoverWeightedService did, for the status and the tests.
type RecoveryStep string

const (
	StepPaused         RecoveryStep = "paused"
	StepFallbackRoute  RecoveryStep = "fallback-route"
	StepStableVerified RecoveryStep = "stable-verified"
	StepRecreated      RecoveryStep = "recreated"
	StepWeightsRead    RecoveryStep = "weights-verified"
	StepRouteRestored  RecoveryStep = "route-restored"
	StepResumed        RecoveryStep = "resumed"
)

// RecoverWeightedService rebuilds a TraefikService lost during a canary (plan section 6.2).
// It does nothing while the TraefikService exists. Otherwise it stops the Rollout from
// advancing, sends the route to the preserved stable path, checks that the stable Service
// has ready endpoints of the stable revision, recreates the weighted service at 100/0, reads
// it back, restores the route and lets the Rollout resume its last step. The Rollout's own
// status never authorizes the rebuild alone.
func (a *Applier) RecoverWeightedService(ctx context.Context, w WeightedRoute) ([]RecoveryStep, error) {
	ref := RefOf(w.Weighted.Object)
	live, err := a.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	if live != nil {
		return nil, nil
	}
	var steps []RecoveryStep

	if err := a.setRolloutPaused(ctx, w.Rollout, true); err != nil {
		return steps, err
	}
	steps = append(steps, StepPaused)

	if _, err := a.Apply(ctx, w.Fallback); err != nil {
		return steps, fmt.Errorf("weighted recovery: fallback route: %w", err)
	}
	steps = append(steps, StepFallbackRoute)

	if err := a.verifyStableEndpoints(ctx, w); err != nil {
		return steps, err
	}
	steps = append(steps, StepStableVerified)

	// Create only: once the object exists, Argo Rollouts may write the weights of the
	// current step at any time, and a declarative write right after would race it.
	recreate := w.Weighted
	recreate.Mode = ModeCreateOnly
	if _, err := a.Apply(ctx, recreate); err != nil {
		return steps, fmt.Errorf("weighted recovery: recreate %s: %w", ref, err)
	}
	steps = append(steps, StepRecreated)

	back, err := a.get(ctx, ref)
	if err != nil {
		return steps, err
	}
	if back == nil {
		return steps, fmt.Errorf("weighted recovery: %s absent after its create", ref)
	}
	if err := a.checkIdentity(back); err != nil {
		return steps, fmt.Errorf("weighted recovery: %w", err)
	}
	if err := sameBackends(w.Weighted.Object, back); err != nil {
		return steps, fmt.Errorf("weighted recovery: %s: %w", ref, err)
	}
	steps = append(steps, StepWeightsRead)

	if _, err := a.Apply(ctx, w.Route); err != nil {
		return steps, fmt.Errorf("weighted recovery: restore route: %w", err)
	}
	steps = append(steps, StepRouteRestored)

	if err := a.setRolloutPaused(ctx, w.Rollout, false); err != nil {
		return steps, err
	}
	steps = append(steps, StepResumed)
	return steps, nil
}

// setRolloutPaused sets spec.paused of the Rollout. spec.paused is the field Argo Rollouts
// reads to stop advancing; the operator owns it through a merge patch of its own.
func (a *Applier) setRolloutPaused(ctx context.Context, ref ObjectRef, paused bool) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(ref.GVK)
	obj.SetNamespace(ref.Namespace)
	obj.SetName(ref.Name)
	patch := fmt.Sprintf(`{"spec":{"paused":%t}}`, paused)
	if err := a.Writer.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(patch)),
		client.FieldOwner(ManagerDeclarative)); err != nil {
		return fmt.Errorf("weighted recovery: set paused=%t on %s: %w", paused, ref, err)
	}
	return nil
}

// verifyStableEndpoints checks that the stable Service has at least one ready endpoint, and
// that every ready endpoint is a pod of the Rollout's stable ReplicaSet.
func (a *Applier) verifyStableEndpoints(ctx context.Context, w WeightedRoute) error {
	rollout, err := a.get(ctx, w.Rollout)
	if err != nil {
		return err
	}
	if rollout == nil {
		return fmt.Errorf("weighted recovery: %s is absent", w.Rollout)
	}
	stableHash, _, err := unstructured.NestedString(rollout.Object, "status", "stableRS")
	if err != nil || stableHash == "" {
		return fmt.Errorf("weighted recovery: %s reports no stable ReplicaSet (%v)", w.Rollout, err)
	}
	slices := &discoveryv1.EndpointSliceList{}
	if err := a.Reader.List(ctx, slices, client.InNamespace(w.Rollout.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: w.StableService}); err != nil {
		return fmt.Errorf("weighted recovery: endpoints of %s: %w", w.StableService, err)
	}
	ready := 0
	for _, slice := range slices.Items {
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready == nil || !*ep.Conditions.Ready {
				continue
			}
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" {
				return fmt.Errorf("weighted recovery: an endpoint of %s is not a pod", w.StableService)
			}
			pod := &unstructured.Unstructured{}
			pod.SetAPIVersion("v1")
			pod.SetKind("Pod")
			if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: w.Rollout.Namespace, Name: ep.TargetRef.Name}, pod); err != nil {
				return fmt.Errorf("weighted recovery: pod %s: %w", ep.TargetRef.Name, err)
			}
			if got := pod.GetLabels()["rollouts-pod-template-hash"]; got != stableHash {
				return fmt.Errorf("weighted recovery: %s serves pod %s of revision %q, the stable one is %q",
					w.StableService, pod.GetName(), got, stableHash)
			}
			ready++
		}
	}
	if ready == 0 {
		return fmt.Errorf("weighted recovery: %s has no ready endpoint", w.StableService)
	}
	return nil
}

// sameBackends checks that the weighted service read back routes to exactly the services the
// desired one names, with weights that add up to 100. The weights themselves may already be
// the ones Argo Rollouts set for the current step.
func sameBackends(desired, live *unstructured.Unstructured) error {
	backends := func(u *unstructured.Unstructured) (map[string]int64, error) {
		list, _, err := unstructured.NestedSlice(u.Object, "spec", "weighted", "services")
		if err != nil {
			return nil, err
		}
		out := map[string]int64{}
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("weighted service entry %v is not an object", item)
			}
			name, _ := m["name"].(string)
			weight, _ := m["weight"].(int64)
			out[name] = weight
		}
		return out, nil
	}
	want, err := backends(desired)
	if err != nil {
		return fmt.Errorf("desired weights: %w", err)
	}
	got, err := backends(live)
	if err != nil {
		return fmt.Errorf("read weights: %w", err)
	}
	total := int64(0)
	for name, weight := range got {
		if _, ok := want[name]; !ok {
			return fmt.Errorf("routes to %q, which the desired service does not name (%v)", name, got)
		}
		total += weight
	}
	if len(got) != len(want) || total != 100 {
		return fmt.Errorf("holds %v, want the services of %v with weights adding up to 100", got, want)
	}
	return nil
}
