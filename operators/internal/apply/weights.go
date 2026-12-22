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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// SafeDistribution is the last distribution the operator proved: every witness agreed on it
// (see ObserveWeights), traffic measured through the host included. The journal keeps it
// while the canary runs, so a recovery never takes its target from what the Rollout reports
// after the loss.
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

// DesiredStep is the step the Rollout asks for, as last read. It is kept apart from the safe
// distribution: Argo Rollouts moves to a step before its weights are written and measured,
// and only a proof makes a step safe.
type DesiredStep struct {
	RolloutUID   types.UID `json:"rolloutUID"`
	StepIndex    int64     `json:"stepIndex"`
	CanaryWeight int64     `json:"canaryWeight"`
	StableHash   string    `json:"stableHash"`
	CanaryHash   string    `json:"canaryHash"`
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
	// StepReturned: ObserveWeights proved a distribution again, on the recreated weighted
	// service, at the safe step or a later one. Until then the recovery stays open.
	StepReturned RecoveryStep = "returned"
)

var recoveryOrder = []RecoveryStep{StepStarted, StepPaused, StepStableRoute, StepEndpointsVerified, StepRecreated,
	StepWeightsVerified, StepTrafficVerified, StepResumed, StepReturned}

// recoveryState is what the journal keeps of a recovery in progress.
type recoveryState struct {
	Step RecoveryStep `json:"step"`
	// Safe is the last safe distribution, copied when the recovery started.
	Safe SafeDistribution `json:"safe"`
	// WasPaused: the Rollout was paused before the recovery, which leaves it paused.
	WasPaused bool `json:"wasPaused"`
	// Recreated is the UID of the weighted service the recovery recreated. Every later step
	// holds only while that object lives; when it is gone again, the recovery goes back to
	// recreating it.
	Recreated types.UID `json:"recreated,omitempty"`
}

// ErrAwaitingReturn: the recovery resumed the Rollout and waits for a distribution proven
// again; it stays open. Calling RecoverWeightedService again checks once more.
var ErrAwaitingReturn = errors.New("weighted recovery waits for a proven distribution")

// maxInvalidations bounds how many times one call recreates a weighted service that keeps
// disappearing.
const maxInvalidations = 3

// ErrRecoveryMismatch: what the recovery reads does not match what it recorded or expects.
var ErrRecoveryMismatch = errors.New("weighted recovery found an unexpected state")

func recoveryKey(ref ObjectRef) string {
	return "recovery." + ref.Namespace + "." + ref.Name
}

func safeKey(ref ObjectRef) string {
	return "safe." + ref.Namespace + "." + ref.Name
}

func desiredKey(ref ObjectRef) string {
	return "desired." + ref.Namespace + "." + ref.Name
}

// ObserveWeights records the step the Rollout asks for, and proves the distribution in
// force. A distribution is proven, and recorded as the safe one, only when every witness
// agrees on it:
//
//   - identities: the Rollout, the weighted service and both Services are this owner's;
//   - configuration: the weighted service routes exactly the two Services, on the desired
//     ports, with the weight of the Rollout's current step (100/0 with no canary);
//   - status: status.canary.weights of the Rollout names the same weights, Services and
//     ReplicaSets;
//   - destinations: every ready endpoint of each Service carrying traffic is a live pod, by
//     UID, of the ReplicaSet the Rollout names, owned by that Rollout;
//   - traffic: the probe measured the weights through the host;
//
// and a second read after the measurement finds all of it unchanged. Otherwise it reports
// why, and the last safe distribution stays the previous one: a torn state (Argo Rollouts
// wrote a weight and not yet its status) is never recorded. The journal is written only when
// something changed.
func (a *Applier) ObserveWeights(ctx context.Context, w WeightedRoute) (bool, string, error) {
	ref := RefOf(w.Weighted.Object)
	first, why, err := a.readDistribution(ctx, w)
	if err != nil || first == nil {
		return false, why, err
	}
	if err := a.setJSON(ctx, desiredKey(ref), first.desired); err != nil {
		return false, "", err
	}
	if why := first.disagreement(w); why != "" {
		return false, why, nil
	}
	if w.Probe == nil {
		return false, "no probe measures traffic", nil
	}
	if err := w.Probe(ctx, first.safe.Weights); err != nil {
		return false, fmt.Sprintf("traffic does not match %v: %v", first.safe.Weights, err), nil
	}
	again, why, err := a.readDistribution(ctx, w)
	if err != nil || again == nil {
		return false, why, err
	}
	if !first.same(again) {
		return false, "the distribution changed while traffic was measured", nil
	}
	return true, "", a.setJSON(ctx, safeKey(ref), first.safe)
}

// distribution is one read of every witness of the distribution in force.
type distribution struct {
	desired  DesiredStep
	safe     SafeDistribution
	status   statusWeights
	wantStep int64
	// pods are the endpoint pods, by Service, of the Services carrying traffic.
	pods map[string][]types.UID
	// mismatch is what a witness read already contradicts.
	mismatch string
	// version identifies what was read, for the second read to compare.
	version []string
}

// statusWeights is status.canary.weights of a Rollout.
type statusWeights struct {
	Canary weightDestination `json:"canary"`
	Stable weightDestination `json:"stable"`
}

type weightDestination struct {
	Weight          int64  `json:"weight"`
	ServiceName     string `json:"serviceName"`
	PodTemplateHash string `json:"podTemplateHash"`
}

func (a *Applier) readDistribution(ctx context.Context, w WeightedRoute) (*distribution, string, error) {
	ref := RefOf(w.Weighted.Object)
	rollout, err := a.ownedObject(ctx, w.Rollout)
	if err != nil {
		return nil, "", err
	}
	ts, err := a.get(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	if ts == nil {
		return nil, fmt.Sprintf("%s is absent", ref), nil
	}
	if _, err := a.authorize(ctx, ts); err != nil {
		return nil, "", err
	}
	stable, canary, err := a.services(ctx, w)
	if err != nil {
		return nil, "", err
	}
	d := &distribution{}
	stableHash, _, _ := unstructured.NestedString(rollout.Object, "status", "stableRS")
	canaryHash, _, _ := unstructured.NestedString(rollout.Object, "status", "currentPodHash")
	index, _, _ := unstructured.NestedInt64(rollout.Object, "status", "currentStepIndex")
	if canaryHash != "" && canaryHash != stableHash {
		if d.wantStep, err = a.stepWeight(ctx, w.Rollout, index); err != nil {
			return nil, "", err
		}
	}
	d.desired = DesiredStep{RolloutUID: rollout.GetUID(), StepIndex: index, CanaryWeight: d.wantStep, StableHash: stableHash, CanaryHash: canaryHash}
	if raw, ok, _ := unstructured.NestedMap(rollout.Object, "status", "canary", "weights"); ok {
		if b, err := json.Marshal(raw); err == nil {
			_ = json.Unmarshal(b, &d.status)
		}
	} else {
		d.mismatch = "the Rollout's status.canary.weights is not written"
	}
	got, err := checkWeights(w.Weighted.Object, ts, w.StableService, w.CanaryService, d.wantStep)
	if err != nil {
		if errors.Is(err, ErrRecoveryMismatch) {
			d.mismatch = err.Error()
			got = nil
		} else {
			return nil, "", err
		}
	}
	d.safe = SafeDistribution{
		RolloutUID: rollout.GetUID(), WeightedUID: ts.GetUID(), StableUID: stable.GetUID(), CanaryUID: canary.GetUID(),
		StepIndex: index, StableHash: stableHash, CanaryHash: canaryHash, Weights: got,
	}
	d.pods = map[string][]types.UID{}
	if d.mismatch == "" {
		for _, svc := range []struct {
			name, hash string
			weight     int64
		}{{w.StableService, stableHash, got[w.StableService]}, {w.CanaryService, canaryHash, got[w.CanaryService]}} {
			if svc.weight == 0 {
				continue
			}
			pods, err := a.verifyEndpoints(ctx, w.Rollout.Namespace, svc.name, svc.hash, rollout.GetUID())
			if errors.Is(err, ErrRecoveryMismatch) {
				d.mismatch = err.Error()
				break
			}
			if err != nil {
				return nil, "", err
			}
			d.pods[svc.name] = pods
		}
	}
	// The Rollout's resourceVersion moves with every status condition Argo Rollouts touches;
	// what the distribution depends on is its step and weights. The weighted service is
	// written only for its weights.
	d.version = []string{fmt.Sprintf("%+v %+v", d.desired, d.status), string(ts.GetUID()), ts.GetResourceVersion(),
		string(stable.GetUID()), string(canary.GetUID())}
	return d, "", nil
}

// disagreement names the first witness that contradicts the others, or "".
func (d *distribution) disagreement(w WeightedRoute) string {
	if d.mismatch != "" {
		return d.mismatch
	}
	if d.safe.Weights[w.CanaryService] != d.wantStep {
		return fmt.Sprintf("the weighted service gives the canary %d, the step asks %d", d.safe.Weights[w.CanaryService], d.wantStep)
	}
	st := d.status
	switch {
	case st.Canary.Weight != d.safe.Weights[w.CanaryService] || st.Stable.Weight != d.safe.Weights[w.StableService]:
		return fmt.Sprintf("the Rollout's status names weights %d/%d, the weighted service holds %v", st.Stable.Weight, st.Canary.Weight, d.safe.Weights)
	case st.Stable.ServiceName != w.StableService || st.Canary.ServiceName != w.CanaryService:
		return fmt.Sprintf("the Rollout's status names Services %q and %q", st.Stable.ServiceName, st.Canary.ServiceName)
	case st.Stable.PodTemplateHash != d.desired.StableHash:
		return fmt.Sprintf("the Rollout's status names stable ReplicaSet %q, its stableRS is %q", st.Stable.PodTemplateHash, d.desired.StableHash)
	case d.wantStep > 0 && st.Canary.PodTemplateHash != d.desired.CanaryHash:
		return fmt.Sprintf("the Rollout's status names canary ReplicaSet %q, its currentPodHash is %q", st.Canary.PodTemplateHash, d.desired.CanaryHash)
	}
	return ""
}

// same reports whether a second read found every witness unchanged.
func (d *distribution) same(o *distribution) bool {
	if !slices.Equal(d.version, o.version) || o.mismatch != "" || len(d.pods) != len(o.pods) {
		return false
	}
	for name, pods := range d.pods {
		if !slices.Equal(pods, o.pods[name]) {
			return false
		}
	}
	return true
}

func (a *Applier) setJSON(ctx context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if prev, _, err := a.Journal.Value(ctx, key); err != nil || prev == string(raw) {
		return err
	}
	return a.Journal.SetValue(ctx, key, string(raw))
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
	invalidations := 0
	for next := slices.Index(recoveryOrder, st.Step) + 1; next < len(recoveryOrder); next++ {
		step := recoveryOrder[next]
		if st.Recreated != "" {
			// Every step after the recreation holds only on the object recreated.
			live, err := a.get(ctx, ref)
			if err != nil {
				return done, err
			}
			if live == nil || live.GetUID() != st.Recreated {
				if invalidations++; invalidations > maxInvalidations {
					return done, fmt.Errorf("%w: %s disappeared %d times during one recovery", ErrRecoveryMismatch, ref, invalidations)
				}
				st.Step, st.Recreated = StepEndpointsVerified, ""
				if err := a.saveRecovery(ctx, key, st); err != nil {
					return done, err
				}
				next = slices.Index(recoveryOrder, StepEndpointsVerified)
				continue
			}
		}
		if err := a.recoveryStep(ctx, w, st, step); err != nil {
			return done, fmt.Errorf("weighted recovery, step %s: %w", step, err)
		}
		st.Step = step
		if step == StepReturned {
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
		if _, err := a.Apply(ctx, w.Weighted); err != nil {
			return err
		}
		live, err := a.ownedObject(ctx, RefOf(w.Weighted.Object))
		if err != nil {
			return err
		}
		st.Recreated = live.GetUID()
		return nil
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
		others, err := a.pausedByOthers(ctx, w.Rollout, st.Safe.RolloutUID)
		if err != nil {
			return err
		}
		if others != "" {
			// Someone paused the Rollout while the recovery ran: that pause stays, and the
			// recovery waits for the return as for a Rollout paused before the loss.
			st.WasPaused = true
			return nil
		}
		return a.setRolloutPaused(ctx, w.Rollout, st.Safe.RolloutUID, false)
	case StepReturned:
		proven, why, err := a.ObserveWeights(ctx, w)
		if err != nil {
			return err
		}
		if !proven {
			return fmt.Errorf("%w: %s", ErrAwaitingReturn, why)
		}
		safe, err := a.safeDistribution(ctx, RefOf(w.Weighted.Object))
		if err != nil {
			return err
		}
		if safe.WeightedUID != st.Recreated || safe.RolloutUID != st.Safe.RolloutUID || safe.StepIndex < st.Safe.StepIndex {
			return fmt.Errorf("%w: proven %+v, the recovery recreated %s from step %d", ErrRecoveryMismatch, safe, st.Recreated, st.Safe.StepIndex)
		}
		return nil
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
	if rollout.GetUID() != safe.RolloutUID {
		return fmt.Errorf("%w: %s is UID %s, the safe distribution was recorded on %s", ErrRecoveryMismatch, w.Rollout, rollout.GetUID(), safe.RolloutUID)
	}
	if hash, _, _ := unstructured.NestedString(rollout.Object, "status", "stableRS"); hash != safe.StableHash {
		return fmt.Errorf("%w: the stable ReplicaSet is %q, the safe distribution was recorded on %q", ErrRecoveryMismatch, hash, safe.StableHash)
	}
	if _, err := a.verifyEndpoints(ctx, w.Rollout.Namespace, w.StableService, safe.StableHash, safe.RolloutUID); err != nil {
		return err
	}
	if safe.Weights[w.CanaryService] > 0 {
		if hash, _, _ := unstructured.NestedString(rollout.Object, "status", "currentPodHash"); hash != safe.CanaryHash {
			return fmt.Errorf("%w: the canary ReplicaSet is %q, the safe distribution was recorded on %q", ErrRecoveryMismatch, hash, safe.CanaryHash)
		}
		_, err := a.verifyEndpoints(ctx, w.Rollout.Namespace, w.CanaryService, safe.CanaryHash, safe.RolloutUID)
		return err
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

// pausedByOthers names who besides the recovery holds spec.paused of the Rollout, or "".
// The recovery pauses with a merge patch of the declarative manager (an Update); any other
// owner of the field, or a pause no entry owns, is someone else's.
func (a *Applier) pausedByOthers(ctx context.Context, ref ObjectRef, uid types.UID) (string, error) {
	live, err := a.get(ctx, ref)
	if err != nil {
		return "", err
	}
	if live == nil || live.GetUID() != uid {
		return "", fmt.Errorf("%w: %s is no longer UID %s", ErrRecoveryMismatch, ref, uid)
	}
	paused, _, _ := unstructured.NestedBool(live.Object, "spec", "paused")
	if !paused {
		return "", nil
	}
	entries, err := ownerEntries(live, "spec.paused")
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "an owner the managed fields do not name", nil
	}
	for _, e := range entries {
		if e.Manager != ManagerDeclarative || e.Operation != metav1.ManagedFieldsOperationUpdate || e.Subresource != "" {
			return e.Manager + "/" + string(e.Operation), nil
		}
	}
	return "", nil
}

func (a *Applier) safeDistribution(ctx context.Context, ref ObjectRef) (SafeDistribution, error) {
	var safe SafeDistribution
	raw, ok, err := a.Journal.Value(ctx, safeKey(ref))
	if err != nil || !ok {
		return safe, err
	}
	return safe, json.Unmarshal([]byte(raw), &safe)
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

// verifyEndpoints checks that a Service has ready endpoints, on the port the Service
// targets, and that each is a live pod by UID (a pod deleted and created again under the same
// name is not the endpoint), of a ReplicaSet with the given template hash whose controller is
// the Rollout. It returns the pods' UIDs, sorted.
func (a *Applier) verifyEndpoints(ctx context.Context, namespace, service, hash string, rollout types.UID) ([]types.UID, error) {
	if hash == "" {
		return nil, fmt.Errorf("%w: no ReplicaSet recorded for %s", ErrRecoveryMismatch, service)
	}
	svc := &corev1.Service{}
	if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: service}, svc); err != nil {
		return nil, fmt.Errorf("Service %s: %w", service, err)
	}
	if sel := svc.Spec.Selector["rollouts-pod-template-hash"]; sel != hash {
		return nil, fmt.Errorf("%w: %s selects template hash %q, the recorded one is %q", ErrRecoveryMismatch, service, sel, hash)
	}
	targetPorts := map[int32]bool{}
	for _, p := range svc.Spec.Ports {
		targetPorts[p.TargetPort.IntVal] = true
	}
	list := &discoveryv1.EndpointSliceList{}
	if err := a.Reader.List(ctx, list, client.InNamespace(namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: service}); err != nil {
		return nil, fmt.Errorf("endpoints of %s: %w", service, err)
	}
	var pods []types.UID
	for _, slice := range list.Items {
		for _, port := range slice.Ports {
			if port.Port == nil || !targetPorts[*port.Port] {
				return nil, fmt.Errorf("%w: %s exposes endpoint port %v, the Service targets %v", ErrRecoveryMismatch, service, port.Port, targetPorts)
			}
		}
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready == nil || !*ep.Conditions.Ready {
				continue
			}
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" {
				return nil, fmt.Errorf("%w: an endpoint of %s is not a pod", ErrRecoveryMismatch, service)
			}
			pod := &corev1.Pod{}
			if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ep.TargetRef.Name}, pod); err != nil {
				return nil, fmt.Errorf("pod %s: %w", ep.TargetRef.Name, err)
			}
			if pod.UID != ep.TargetRef.UID {
				return nil, fmt.Errorf("%w: an endpoint of %s names pod %s UID %s, the pod of that name is %s",
					ErrRecoveryMismatch, service, pod.Name, ep.TargetRef.UID, pod.UID)
			}
			if got := pod.Labels["rollouts-pod-template-hash"]; got != hash {
				return nil, fmt.Errorf("%w: %s serves pod %s of revision %q, the recorded one is %q",
					ErrRecoveryMismatch, service, pod.Name, got, hash)
			}
			if err := a.verifyReplicaSet(ctx, pod, hash, rollout); err != nil {
				return nil, err
			}
			pods = append(pods, pod.UID)
		}
	}
	if len(pods) == 0 {
		return nil, fmt.Errorf("%w: %s has no ready endpoint", ErrRecoveryMismatch, service)
	}
	slices.Sort(pods)
	return pods, nil
}

// verifyReplicaSet checks the pod's controller is a live ReplicaSet, by UID, with the given
// template hash, whose controller is the Rollout.
func (a *Applier) verifyReplicaSet(ctx context.Context, pod *corev1.Pod, hash string, rollout types.UID) error {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" {
		return fmt.Errorf("%w: pod %s has no ReplicaSet controller", ErrRecoveryMismatch, pod.Name)
	}
	rs := &appsv1.ReplicaSet{}
	if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, rs); err != nil {
		return fmt.Errorf("ReplicaSet %s: %w", owner.Name, err)
	}
	if rs.UID != owner.UID || rs.Labels["rollouts-pod-template-hash"] != hash {
		return fmt.Errorf("%w: pod %s belongs to ReplicaSet %s UID %s, which is UID %s with hash %q, want hash %q",
			ErrRecoveryMismatch, pod.Name, owner.Name, owner.UID, rs.UID, rs.Labels["rollouts-pod-template-hash"], hash)
	}
	if c := metav1.GetControllerOf(rs); c == nil || c.Kind != "Rollout" || c.UID != rollout {
		return fmt.Errorf("%w: ReplicaSet %s is not controlled by the Rollout %s", ErrRecoveryMismatch, rs.Name, rollout)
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
