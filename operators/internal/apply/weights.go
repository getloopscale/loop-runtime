// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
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
	// StableService and CanaryService name the Services of the Rollout.
	StableService string
	CanaryService string
	// Probe sends requests through the route and fails unless they all succeed. The
	// Rollout resumes only after it passed on the restored route.
	Probe func(ctx context.Context) error
}

// RecoveryStep names how far a recovery got. The journal keeps it, so a new process resumes
// where the last one stopped.
type RecoveryStep string

const (
	StepStarted         RecoveryStep = "started"
	StepPaused          RecoveryStep = "paused"
	StepFallbackRoute   RecoveryStep = "fallback-route"
	StepStableVerified  RecoveryStep = "stable-verified"
	StepRecreated       RecoveryStep = "recreated"
	StepWeightsVerified RecoveryStep = "weights-verified"
	StepRouteRestored   RecoveryStep = "route-restored"
	StepTrafficVerified RecoveryStep = "traffic-verified"
	StepResumed         RecoveryStep = "resumed"
)

var recoveryOrder = []RecoveryStep{StepStarted, StepPaused, StepFallbackRoute, StepStableVerified, StepRecreated,
	StepWeightsVerified, StepRouteRestored, StepTrafficVerified, StepResumed}

// recoveryState is what the journal keeps of a recovery in progress.
type recoveryState struct {
	Step       RecoveryStep `json:"step"`
	RolloutUID types.UID    `json:"rolloutUID"`
	// StableHash is the stable ReplicaSet the fallback route was verified against.
	StableHash string `json:"stableHash,omitempty"`
	// DesiredStep is the canary step the Rollout was at when the weighted service was lost.
	DesiredStep int64 `json:"desiredStep"`
	// Verified is the last distribution read back from the recreated weighted service.
	Verified map[string]int64 `json:"verified,omitempty"`
}

// ErrRecoveryMismatch: what the recovery reads does not match what it recorded or expects.
var ErrRecoveryMismatch = errors.New("weighted recovery found an unexpected state")

func recoveryKey(ref ObjectRef) string {
	return "recovery." + ref.Namespace + "." + ref.Name
}

// RecoverWeightedService rebuilds a TraefikService lost during a canary (plan section 6.2)
// and returns the steps this call completed. Each step is recorded in the journal after its
// evidence, so a new process resumes a recovery an earlier one left halfway, even after the
// TraefikService exists again. Without a recovery in progress, it does nothing while the
// TraefikService exists.
//
// The steps: pause the Rollout (journaled, conditional on its resourceVersion), send the route
// to the preserved stable path, verify the stable Service's ready endpoints belong to the
// stable ReplicaSet on the Service's port, recreate the weighted service at 100/0, read it
// back (exactly the stable and canary Services on their ports, weights adding up to 100 and
// either 100/0 or the weight of the Rollout's current step), restore the route, prove
// traffic through it, and resume the Rollout. The Rollout's own status never authorizes the
// rebuild alone.
func (a *Applier) RecoverWeightedService(ctx context.Context, w WeightedRoute) ([]RecoveryStep, error) {
	key := recoveryKey(RefOf(w.Weighted.Object))
	// A CREATE an earlier process sent may have stored the weighted service; its identity is
	// recorded before this one decides anything.
	if _, err := a.Resolve(ctx); err != nil {
		return nil, err
	}
	st, err := a.loadRecovery(ctx, key)
	if err != nil {
		return nil, err
	}
	rollout, err := a.get(ctx, w.Rollout)
	if err != nil {
		return nil, err
	}
	if rollout == nil {
		return nil, fmt.Errorf("%w: %s is absent", ErrRecoveryMismatch, w.Rollout)
	}
	if _, err := a.authorize(ctx, rollout); err != nil {
		return nil, fmt.Errorf("weighted recovery: %w", err)
	}
	if st == nil {
		ts, err := a.get(ctx, RefOf(w.Weighted.Object))
		if err != nil {
			return nil, err
		}
		if ts != nil {
			return nil, nil
		}
		step, _, _ := unstructured.NestedInt64(rollout.Object, "status", "currentStepIndex")
		st = &recoveryState{Step: StepStarted, RolloutUID: rollout.GetUID(), DesiredStep: step}
		if err := a.saveRecovery(ctx, key, st); err != nil {
			return nil, err
		}
	}
	if rollout.GetUID() != st.RolloutUID {
		return nil, fmt.Errorf("%w: %s is UID %s, the recovery started on %s", ErrRecoveryMismatch, w.Rollout, rollout.GetUID(), st.RolloutUID)
	}

	var done []RecoveryStep
	for next := slices.Index(recoveryOrder, st.Step) + 1; next < len(recoveryOrder); next++ {
		step := recoveryOrder[next]
		if err := a.recoveryStep(ctx, w, st, step); err != nil {
			return done, fmt.Errorf("weighted recovery, step %s: %w", step, err)
		}
		st.Step = step
		if step == StepResumed {
			if err := a.Journal.SetValue(ctx, key, ""); err != nil {
				return done, err
			}
		} else if err := a.saveRecovery(ctx, key, st); err != nil {
			return done, err
		}
		done = append(done, step)
	}
	return done, nil
}

func (a *Applier) recoveryStep(ctx context.Context, w WeightedRoute, st *recoveryState, step RecoveryStep) error {
	switch step {
	case StepPaused:
		return a.setRolloutPaused(ctx, w.Rollout, st.RolloutUID, true)
	case StepFallbackRoute:
		_, err := a.Apply(ctx, w.Fallback)
		return err
	case StepStableVerified:
		hash, err := a.verifyStableEndpoints(ctx, w)
		st.StableHash = hash
		return err
	case StepRecreated:
		// Under a canary the matrix writes the weighted list on CREATE only: once the object
		// exists, Argo Rollouts writes the weights of the current step, and no later apply of
		// the operator declares them.
		_, err := a.Apply(ctx, w.Weighted)
		return err
	case StepWeightsVerified:
		got, err := a.verifyWeights(ctx, w, st)
		st.Verified = got
		return err
	case StepRouteRestored:
		_, err := a.Apply(ctx, w.Route)
		return err
	case StepTrafficVerified:
		if w.Probe == nil {
			return fmt.Errorf("%w: no probe proves traffic on the restored route", ErrRecoveryMismatch)
		}
		return w.Probe(ctx)
	case StepResumed:
		return a.setRolloutPaused(ctx, w.Rollout, st.RolloutUID, false)
	}
	return fmt.Errorf("unknown recovery step %q", step)
}

func (a *Applier) loadRecovery(ctx context.Context, key string) (*recoveryState, error) {
	raw, ok, err := a.Journal.Value(ctx, key)
	if err != nil || !ok {
		return nil, err
	}
	st := &recoveryState{}
	if err := json.Unmarshal([]byte(raw), st); err != nil {
		return nil, fmt.Errorf("weighted recovery: decode %s: %w", key, err)
	}
	return st, nil
}

func (a *Applier) saveRecovery(ctx context.Context, key string, st *recoveryState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return a.Journal.SetValue(ctx, key, string(raw))
}

// setRolloutPaused sets spec.paused of the Rollout with a journaled merge patch conditional on
// the resourceVersion read, after checking the Rollout is still the one the recovery started
// on. A concurrent status write moves the resourceVersion; the patch is then built again from
// a new read. It does nothing when the field already holds the value.
func (a *Applier) setRolloutPaused(ctx context.Context, ref ObjectRef, uid types.UID, paused bool) error {
	for {
		live, err := a.get(ctx, ref)
		if err != nil {
			return err
		}
		if live == nil || live.GetUID() != uid {
			return fmt.Errorf("%w: %s is no longer UID %s", ErrRecoveryMismatch, ref, uid)
		}
		if now, _, _ := unstructured.NestedBool(live.Object, "spec", "paused"); now == paused {
			return nil
		}
		patch, err := json.Marshal(map[string]any{
			"metadata": map[string]any{"resourceVersion": live.GetResourceVersion()},
			"spec":     map[string]any{"paused": paused},
		})
		if err != nil {
			return err
		}
		err = a.patchAs(ctx, live.DeepCopy(), RefOf(live), patch, ManagerDeclarative)
		var pre *PreconditionError
		if errors.As(err, &pre) {
			continue
		}
		return err
	}
}

// verifyStableEndpoints checks that the stable Service has ready endpoints, all of them pods
// of the Rollout's stable ReplicaSet, on the port the Service targets, and returns the stable
// template hash.
func (a *Applier) verifyStableEndpoints(ctx context.Context, w WeightedRoute) (string, error) {
	rollout, err := a.get(ctx, w.Rollout)
	if err != nil {
		return "", err
	}
	stableHash, _, err := unstructured.NestedString(rollout.Object, "status", "stableRS")
	if err != nil || stableHash == "" {
		return "", fmt.Errorf("%w: %s reports no stable ReplicaSet (%v)", ErrRecoveryMismatch, w.Rollout, err)
	}
	svc := &corev1.Service{}
	if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: w.Rollout.Namespace, Name: w.StableService}, svc); err != nil {
		return "", fmt.Errorf("stable Service %s: %w", w.StableService, err)
	}
	if sel := svc.Spec.Selector["rollouts-pod-template-hash"]; sel != stableHash {
		return "", fmt.Errorf("%w: %s selects template hash %q, the stable one is %q", ErrRecoveryMismatch, w.StableService, sel, stableHash)
	}
	targetPorts := map[int32]bool{}
	for _, p := range svc.Spec.Ports {
		targetPorts[p.TargetPort.IntVal] = true
	}
	slices := &discoveryv1.EndpointSliceList{}
	if err := a.Reader.List(ctx, slices, client.InNamespace(w.Rollout.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: w.StableService}); err != nil {
		return "", fmt.Errorf("endpoints of %s: %w", w.StableService, err)
	}
	ready := 0
	for _, slice := range slices.Items {
		for _, port := range slice.Ports {
			if port.Port == nil || !targetPorts[*port.Port] {
				return "", fmt.Errorf("%w: %s exposes endpoint port %v, the Service targets %v", ErrRecoveryMismatch, w.StableService, port.Port, targetPorts)
			}
		}
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready == nil || !*ep.Conditions.Ready {
				continue
			}
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" {
				return "", fmt.Errorf("%w: an endpoint of %s is not a pod", ErrRecoveryMismatch, w.StableService)
			}
			pod := &corev1.Pod{}
			if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: w.Rollout.Namespace, Name: ep.TargetRef.Name}, pod); err != nil {
				return "", fmt.Errorf("pod %s: %w", ep.TargetRef.Name, err)
			}
			if got := pod.Labels["rollouts-pod-template-hash"]; got != stableHash {
				return "", fmt.Errorf("%w: %s serves pod %s of revision %q, the stable one is %q",
					ErrRecoveryMismatch, w.StableService, pod.Name, got, stableHash)
			}
			ready++
		}
	}
	if ready == 0 {
		return "", fmt.Errorf("%w: %s has no ready endpoint", ErrRecoveryMismatch, w.StableService)
	}
	return stableHash, nil
}

// verifyWeights reads the recreated weighted service back and checks it routes to exactly the
// stable and canary Services, each once, on the ports the desired one names, in its own
// namespace, with weights adding up to 100 that are either the bootstrap 100/0 or the weight
// of the step the Rollout was at.
func (a *Applier) verifyWeights(ctx context.Context, w WeightedRoute, st *recoveryState) (map[string]int64, error) {
	ref := RefOf(w.Weighted.Object)
	back, err := a.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	if back == nil {
		return nil, fmt.Errorf("%w: %s absent after its create", ErrRecoveryMismatch, ref)
	}
	if _, err := a.authorize(ctx, back); err != nil {
		return nil, err
	}
	stepWeight, err := a.stepWeight(ctx, w.Rollout, st.DesiredStep)
	if err != nil {
		return nil, err
	}
	return checkWeights(w.Weighted.Object, back, w.StableService, w.CanaryService, stepWeight)
}

// checkWeights compares the weighted service read back with the desired one: exactly the
// stable and canary Services, each once, on the desired ports, in its own namespace, with
// weights adding up to 100 and the canary at 0 (bootstrap) or at stepWeight.
func checkWeights(desired, back *unstructured.Unstructured, stable, canary string, stepWeight int64) (map[string]int64, error) {
	ref := RefOf(back)
	want, err := backends(desired)
	if err != nil {
		return nil, err
	}
	got, err := backends(back)
	if err != nil {
		return nil, err
	}
	if len(got) != 2 || len(want) != 2 {
		return nil, fmt.Errorf("%w: %s routes to %v, want the two services of %v", ErrRecoveryMismatch, ref, got, want)
	}
	weights := map[string]int64{}
	total := int64(0)
	for name, b := range got {
		if name != stable && name != canary {
			return nil, fmt.Errorf("%w: %s routes to %q, neither %s nor %s", ErrRecoveryMismatch, ref, name, stable, canary)
		}
		d, ok := want[name]
		if !ok || b.port != d.port || (b.namespace != "" && b.namespace != ref.Namespace) || (b.kind != "" && b.kind != "Service") {
			return nil, fmt.Errorf("%w: %s routes to %s %+v, the desired service is %+v", ErrRecoveryMismatch, ref, name, b, d)
		}
		weights[name] = b.weight
		total += b.weight
	}
	if total != 100 {
		return nil, fmt.Errorf("%w: %s holds weights %v, adding up to %d", ErrRecoveryMismatch, ref, weights, total)
	}
	if c := weights[canary]; c != 0 && c != stepWeight {
		return nil, fmt.Errorf("%w: %s gives the canary %d, allowed are 0 (bootstrap) and %d (the step's)", ErrRecoveryMismatch, ref, c, stepWeight)
	}
	return weights, nil
}

// stepWeight returns the canary weight in force at step index: the last setWeight at or
// before it.
func (a *Applier) stepWeight(ctx context.Context, ref ObjectRef, index int64) (int64, error) {
	rollout, err := a.get(ctx, ref)
	if err != nil {
		return 0, err
	}
	if rollout == nil {
		return 0, fmt.Errorf("%w: %s is absent", ErrRecoveryMismatch, ref)
	}
	steps, _, err := unstructured.NestedSlice(rollout.Object, "spec", "strategy", "canary", "steps")
	if err != nil {
		return 0, err
	}
	weight := int64(0)
	for i := int64(0); i < int64(len(steps)) && i <= index; i++ {
		if m, ok := steps[i].(map[string]any); ok {
			if sw, ok := m["setWeight"].(int64); ok {
				weight = sw
			}
		}
	}
	return weight, nil
}

type backend struct {
	port      int64
	weight    int64
	namespace string
	kind      string
}

func backends(u *unstructured.Unstructured) (map[string]backend, error) {
	list, _, err := unstructured.NestedSlice(u.Object, "spec", "weighted", "services")
	if err != nil {
		return nil, err
	}
	out := map[string]backend{}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: weighted service entry %v is not an object", ErrRecoveryMismatch, item)
		}
		name, _ := m["name"].(string)
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("%w: %s appears twice in the weighted services", ErrRecoveryMismatch, name)
		}
		b := backend{}
		b.port, _ = m["port"].(int64)
		b.weight, _ = m["weight"].(int64)
		b.namespace, _ = m["namespace"].(string)
		b.kind, _ = m["kind"].(string)
		out[name] = b
	}
	return out, nil
}
