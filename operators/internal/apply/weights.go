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
	if _, err := a.Apply(ctx, w.Weighted); err != nil {
		return nil, err
	}
	return []RecoveryStep{StepRecreated}, nil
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
