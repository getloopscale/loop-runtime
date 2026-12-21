// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WeightedRoute is the traffic path of one server with a canary: the weighted TraefikService
// Argo Rollouts drives, routed at a high priority, and a route at a lower priority straight to
// the stable Service. The stable path does not depend on the weighted object: when the
// TraefikService disappears, Traefik drops the router that names it and the stable route
// serves alone until the weighted one is back.
type WeightedRoute struct {
	// Rollout is the canary Rollout.
	Rollout ObjectRef
	// Weighted is the TraefikService as bootstrapped: stable 100, canary 0.
	Weighted Desired
	// StableRoute is the IngressRoute to the stable Service, at the lower priority.
	StableRoute Desired
	// StableService and CanaryService name the Services of the Rollout.
	StableService string
	CanaryService string
	// Probe sends requests through the host and fails unless every one succeeds and each
	// Service's share of them matches weights (percent by Service name). The Rollout
	// resumes only after it passed against the weights read back.
	Probe func(ctx context.Context, weights map[string]int64) error
}

// SafeDistribution is the last distribution the operator observed consistent: the weighted
// service routing exactly the weight of the Rollout's current step, on the Services and
// ReplicaSets it names. The journal keeps it while the canary runs, so a recovery never takes
// its target from what the Rollout reports after the loss.
type SafeDistribution struct {
	RolloutUID  types.UID        `json:"rolloutUID"`
	WeightedUID types.UID        `json:"weightedUID"`
	StableUID   types.UID        `json:"stableUID"`
	CanaryUID   types.UID        `json:"canaryUID"`
	StepIndex   int64            `json:"stepIndex"`
	StableHash  string           `json:"stableHash"`
	CanaryHash  string           `json:"canaryHash"`
	Weights     map[string]int64 `json:"weights"`
}

// RecoveryStep names how far a recovery got. The journal keeps it, so a new process resumes
// where the last one stopped.
type RecoveryStep string

const (
	StepStarted           RecoveryStep = "started"
	StepPaused            RecoveryStep = "paused"
	StepStableRoute       RecoveryStep = "stable-route"
	StepEndpointsVerified RecoveryStep = "endpoints-verified"
	StepRecreated         RecoveryStep = "recreated"
	StepWeightsVerified   RecoveryStep = "weights-verified"
	StepTrafficVerified   RecoveryStep = "traffic-verified"
	StepResumed           RecoveryStep = "resumed"
)

var recoveryOrder = []RecoveryStep{StepStarted, StepPaused, StepStableRoute, StepEndpointsVerified, StepRecreated,
	StepWeightsVerified, StepTrafficVerified, StepResumed}

// recoveryState is what the journal keeps of a recovery in progress.
type recoveryState struct {
	Step RecoveryStep `json:"step"`
	// Safe is the last safe distribution, copied when the recovery started.
	Safe SafeDistribution `json:"safe"`
	// WasPaused: the Rollout was paused before the recovery, which leaves it paused.
	WasPaused bool `json:"wasPaused"`
}

// ErrRecoveryMismatch: what the recovery reads does not match what it recorded or expects.
var ErrRecoveryMismatch = errors.New("weighted recovery found an unexpected state")

func recoveryKey(ref ObjectRef) string {
	return "recovery." + ref.Namespace + "." + ref.Name
}

func safeKey(ref ObjectRef) string {
	return "safe." + ref.Namespace + "." + ref.Name
}

// ObserveWeights records the distribution in force when it is consistent: the weighted
// service, the Rollout and both Services are this owner's, and the weights read are exactly
// those of the Rollout's current step (100/0 when no canary is in progress). It writes the
// journal only when the distribution changed, and reports whether it was consistent. A torn
// state (Argo Rollouts wrote a weight and has not yet written its step) is not recorded: the
// last safe distribution stays the previous one.
func (a *Applier) ObserveWeights(ctx context.Context, w WeightedRoute) (bool, error) {
	ref := RefOf(w.Weighted.Object)
	rollout, err := a.ownedObject(ctx, w.Rollout)
	if err != nil {
		return false, err
	}
	ts, err := a.ownedObject(ctx, ref)
	if err != nil {
		return false, err
	}
	stable, canary, err := a.services(ctx, w)
	if err != nil {
		return false, err
	}
	stableHash, _, _ := unstructured.NestedString(rollout.Object, "status", "stableRS")
	canaryHash, _, _ := unstructured.NestedString(rollout.Object, "status", "currentPodHash")
	index, _, _ := unstructured.NestedInt64(rollout.Object, "status", "currentStepIndex")
	want := int64(0)
	if canaryHash != "" && canaryHash != stableHash {
		if want, err = a.stepWeight(ctx, w.Rollout, index); err != nil {
			return false, err
		}
	}
	got, err := checkWeights(w.Weighted.Object, ts, w.StableService, w.CanaryService, want)
	if err != nil || got[w.CanaryService] != want {
		return false, nil
	}
	safe := SafeDistribution{
		RolloutUID: rollout.GetUID(), WeightedUID: ts.GetUID(), StableUID: stable.GetUID(), CanaryUID: canary.GetUID(),
		StepIndex: index, StableHash: stableHash, CanaryHash: canaryHash, Weights: got,
	}
	raw, err := json.Marshal(safe)
	if err != nil {
		return false, err
	}
	if prev, _, err := a.Journal.Value(ctx, safeKey(ref)); err != nil || prev == string(raw) {
		return err == nil, err
	}
	return true, a.Journal.SetValue(ctx, safeKey(ref), string(raw))
}

// RecoverWeightedService rebuilds a TraefikService lost during a canary (plan section 6.2)
// and returns the steps this call completed. Each step is recorded in the journal after its
// evidence, so a new process resumes a recovery an earlier one left halfway, even after the
// TraefikService exists again. Without a recovery in progress, it does nothing while the
// TraefikService exists.
//
// The target is the last safe distribution ObserveWeights recorded, never what the Rollout
// reports after the loss. The steps: pause the Rollout (unless it was paused already), make
// sure the stable route exists, verify the ready endpoints of both Services belong to the
// recorded ReplicaSets on the ports the Services target, recreate the weighted service at
// 100/0, read it back (exactly the two Services, on their ports, at 100/0 or the recorded
// weight), measure traffic against what was read, and resume. Right before resuming, every
// verification runs again on fresh reads, so a verification an earlier process made never
// authorizes the resume on its own.
func (a *Applier) RecoverWeightedService(ctx context.Context, w WeightedRoute) ([]RecoveryStep, error) {
	ref := RefOf(w.Weighted.Object)
	key := recoveryKey(ref)
	// A CREATE an earlier process sent may have stored the weighted service; its identity is
	// recorded before this one decides anything.
	if _, err := a.Resolve(ctx); err != nil {
		return nil, err
	}
	st, err := a.loadRecovery(ctx, key)
	if err != nil {
		return nil, err
	}
	rollout, err := a.ownedObject(ctx, w.Rollout)
	if err != nil {
		return nil, fmt.Errorf("weighted recovery: %w", err)
	}
	if st == nil {
		ts, err := a.get(ctx, ref)
		if err != nil {
			return nil, err
		}
		if ts != nil {
			return nil, nil
		}
		raw, ok, err := a.Journal.Value(ctx, safeKey(ref))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w: no safe distribution of %s was recorded; the recovery has no target", ErrRecoveryMismatch, ref)
		}
		st = &recoveryState{Step: StepStarted}
		if err := json.Unmarshal([]byte(raw), &st.Safe); err != nil {
			return nil, fmt.Errorf("weighted recovery: decode %s: %w", safeKey(ref), err)
		}
		st.WasPaused, _, _ = unstructured.NestedBool(rollout.Object, "spec", "paused")
		if err := a.saveRecovery(ctx, key, st); err != nil {
			return nil, err
		}
	}
	if rollout.GetUID() != st.Safe.RolloutUID {
		return nil, fmt.Errorf("%w: %s is UID %s, the safe distribution was recorded on %s", ErrRecoveryMismatch, w.Rollout, rollout.GetUID(), st.Safe.RolloutUID)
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
		if st.WasPaused {
			return nil
		}
		return a.setRolloutPaused(ctx, w.Rollout, st.Safe.RolloutUID, true)
	case StepStableRoute:
		_, err := a.Apply(ctx, w.StableRoute)
		return err
	case StepEndpointsVerified:
		return a.verifyEndpointSets(ctx, w, st.Safe)
	case StepRecreated:
		// Under a canary the matrix writes the weighted list on CREATE only: once the object
		// exists, Argo Rollouts writes the weights of the current step, and no later apply of
		// the operator declares them.
		_, err := a.Apply(ctx, w.Weighted)
		return err
	case StepWeightsVerified:
		_, err := a.verifyWeights(ctx, w, st.Safe)
		return err
	case StepTrafficVerified:
		return a.verifyTraffic(ctx, w, st.Safe)
	case StepResumed:
		// Every verification again, on fresh reads, right before the write that resumes.
		if err := a.verifyEndpointSets(ctx, w, st.Safe); err != nil {
			return err
		}
		if err := a.verifyTraffic(ctx, w, st.Safe); err != nil {
			return err
		}
		if st.WasPaused {
			return nil
		}
		return a.setRolloutPaused(ctx, w.Rollout, st.Safe.RolloutUID, false)
	}
	return fmt.Errorf("unknown recovery step %q", step)
}

// verifyTraffic reads the weighted service back and measures traffic against its weights.
// Argo Rollouts may write the step weight while the probe measures: the weights are read
// again after the measurement, and a measurement across a change is taken again.
func (a *Applier) verifyTraffic(ctx context.Context, w WeightedRoute, safe SafeDistribution) error {
	if w.Probe == nil {
		return fmt.Errorf("%w: no probe measures traffic", ErrRecoveryMismatch)
	}
	for attempt := 0; attempt < trafficAttempts; attempt++ {
		before, err := a.verifyWeights(ctx, w, safe)
		if err != nil {
			return err
		}
		probeErr := w.Probe(ctx, before)
		after, err := a.verifyWeights(ctx, w, safe)
		if err != nil {
			return err
		}
		if maps.Equal(before, after) {
			return probeErr
		}
	}
	return fmt.Errorf("%w: the weights moved under %d measurements in a row", ErrRecoveryMismatch, trafficAttempts)
}

// trafficAttempts bounds the measurements taken again because the weights moved.
const trafficAttempts = 5

// verifyEndpointSets checks both Services are still the ones recorded, and that their ready
// endpoints belong to the recorded ReplicaSets: the stable one always, the canary one when the
// recorded distribution sends it traffic.
func (a *Applier) verifyEndpointSets(ctx context.Context, w WeightedRoute, safe SafeDistribution) error {
	stable, canary, err := a.services(ctx, w)
	if err != nil {
		return err
	}
	if stable.GetUID() != safe.StableUID || canary.GetUID() != safe.CanaryUID {
		return fmt.Errorf("%w: the Services are %s and %s, the safe distribution was recorded on %s and %s",
			ErrRecoveryMismatch, stable.GetUID(), canary.GetUID(), safe.StableUID, safe.CanaryUID)
	}
	rollout, err := a.ownedObject(ctx, w.Rollout)
	if err != nil {
		return err
	}
	if hash, _, _ := unstructured.NestedString(rollout.Object, "status", "stableRS"); hash != safe.StableHash {
		return fmt.Errorf("%w: the stable ReplicaSet is %q, the safe distribution was recorded on %q", ErrRecoveryMismatch, hash, safe.StableHash)
	}
	if err := a.verifyEndpoints(ctx, w.Rollout.Namespace, w.StableService, safe.StableHash); err != nil {
		return err
	}
	if safe.Weights[w.CanaryService] > 0 {
		return a.verifyEndpoints(ctx, w.Rollout.Namespace, w.CanaryService, safe.CanaryHash)
	}
	return nil
}

// services reads the stable and canary Services, which must be this owner's.
func (a *Applier) services(ctx context.Context, w WeightedRoute) (*unstructured.Unstructured, *unstructured.Unstructured, error) {
	gvk := corev1.SchemeGroupVersion.WithKind("Service")
	stable, err := a.ownedObject(ctx, ObjectRef{GVK: gvk, Namespace: w.Rollout.Namespace, Name: w.StableService})
	if err != nil {
		return nil, nil, err
	}
	canary, err := a.ownedObject(ctx, ObjectRef{GVK: gvk, Namespace: w.Rollout.Namespace, Name: w.CanaryService})
	if err != nil {
		return nil, nil, err
	}
	return stable, canary, nil
}

// ownedObject reads an object that must exist and be this owner's.
func (a *Applier) ownedObject(ctx context.Context, ref ObjectRef) (*unstructured.Unstructured, error) {
	live, err := a.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	if live == nil {
		return nil, fmt.Errorf("%w: %s is absent", ErrRecoveryMismatch, ref)
	}
	if _, err := a.authorize(ctx, live); err != nil {
		return nil, err
	}
	return live, nil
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
			"metadata": map[string]any{"resourceVersion": live.GetResourceVersion(), "uid": live.GetUID()},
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

// verifyEndpoints checks that a Service has ready endpoints, all of them pods of the
// ReplicaSet with the given template hash, on the port the Service targets.
func (a *Applier) verifyEndpoints(ctx context.Context, namespace, service, hash string) error {
	if hash == "" {
		return fmt.Errorf("%w: no ReplicaSet recorded for %s", ErrRecoveryMismatch, service)
	}
	svc := &corev1.Service{}
	if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: service}, svc); err != nil {
		return fmt.Errorf("Service %s: %w", service, err)
	}
	if sel := svc.Spec.Selector["rollouts-pod-template-hash"]; sel != hash {
		return fmt.Errorf("%w: %s selects template hash %q, the recorded one is %q", ErrRecoveryMismatch, service, sel, hash)
	}
	targetPorts := map[int32]bool{}
	for _, p := range svc.Spec.Ports {
		targetPorts[p.TargetPort.IntVal] = true
	}
	slices := &discoveryv1.EndpointSliceList{}
	if err := a.Reader.List(ctx, slices, client.InNamespace(namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: service}); err != nil {
		return fmt.Errorf("endpoints of %s: %w", service, err)
	}
	ready := 0
	for _, slice := range slices.Items {
		for _, port := range slice.Ports {
			if port.Port == nil || !targetPorts[*port.Port] {
				return fmt.Errorf("%w: %s exposes endpoint port %v, the Service targets %v", ErrRecoveryMismatch, service, port.Port, targetPorts)
			}
		}
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready == nil || !*ep.Conditions.Ready {
				continue
			}
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" {
				return fmt.Errorf("%w: an endpoint of %s is not a pod", ErrRecoveryMismatch, service)
			}
			pod := &corev1.Pod{}
			if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ep.TargetRef.Name}, pod); err != nil {
				return fmt.Errorf("pod %s: %w", ep.TargetRef.Name, err)
			}
			if got := pod.Labels["rollouts-pod-template-hash"]; got != hash {
				return fmt.Errorf("%w: %s serves pod %s of revision %q, the recorded one is %q",
					ErrRecoveryMismatch, service, pod.Name, got, hash)
			}
			ready++
		}
	}
	if ready == 0 {
		return fmt.Errorf("%w: %s has no ready endpoint", ErrRecoveryMismatch, service)
	}
	return nil
}

// verifyWeights reads the weighted service back and checks it routes to exactly the stable
// and canary Services, each once, on the ports the desired one names, in its own namespace,
// with weights adding up to 100 that are either the bootstrap 100/0 or the recorded safe
// weight. It must be this owner's, and not the UID that was lost.
func (a *Applier) verifyWeights(ctx context.Context, w WeightedRoute, safe SafeDistribution) (map[string]int64, error) {
	ref := RefOf(w.Weighted.Object)
	back, err := a.ownedObject(ctx, ref)
	if err != nil {
		return nil, err
	}
	if back.GetUID() == safe.WeightedUID {
		return nil, fmt.Errorf("%w: %s is still the UID that was lost", ErrRecoveryMismatch, ref)
	}
	return checkWeights(w.Weighted.Object, back, w.StableService, w.CanaryService, safe.Weights[w.CanaryService])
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
