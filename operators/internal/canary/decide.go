// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package canary promotes a server from its confirmed Deployment to its candidate by steps,
// through a TraefikService that weighs the two Services. The operator is the only writer of
// the weights. A route of lower priority leads straight to the confirmed Service, so the
// served path never depends on the weighted object.
//
// The steps follow the canary of formal/delivery/ApplyDesign.tla. The operator publishes a
// step, verifies that every router serves it, certifies it, and only then publishes the next
// one (GPublishBeforeAdvance). A step the operator would not have published is someone else's
// write. When the weighted object disappears, or its weights are not what the operator
// published, the operator records a loss: it freezes the last certified step and opens a new
// recovery generation. The recovery recreates the object at the first step (all traffic to
// the confirmed Service), publishes the frozen step again, and verifies only that step
// (VerifyEndpoints); it resumes once the frozen step is certified on the recovery generation
// in force and on the recreated object (GResumeExact). Evidence names the generation, the
// object and the step it was taken on, and certifies nothing else (GInvalidateOnLoss): a loss
// in the middle of a recovery opens another generation, and evidence of the last one is void.
// The last step certified holds until the stable route moves to the candidate, which is not
// this package's yet; a loss there is recovered like any other.
//
// A promotion holds only while its objects are the ones it started with: the identity of the
// two Services and workloads, where the Services send traffic, and the route.
package canary

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
)

// Steps are the candidate's weight at each step, in percent. Step 0 sends every request to
// the confirmed Service, the last step every request to the candidate.
var Steps = []int64{0, 20, 50, 100}

// last is the index of the last step.
var last = len(Steps) - 1

// Phase is where a promotion is.
type Phase string

const (
	// PhaseStarting: the first weighted object is being created and certified at step 0.
	PhaseStarting Phase = "Starting"
	// PhaseProgress: the steps advance, each certified before the next. At the last step
	// certified the promotion waits for the stable route to move to the candidate.
	PhaseProgress Phase = "Progress"
	// PhaseRecovering: the weighted object was lost; the recovery brings back the frozen step.
	PhaseRecovering Phase = "Recovering"
)

// Identity is what the promotion's objects were when it started: the UIDs of the two
// Services and the two workloads, a digest of the workloads' pod templates, a digest of where
// the Services send traffic (their selectors and ports), and the rule of the weighted route. Evidence about a step holds
// only for this identity.
type Identity struct {
	ConfirmedService  types.UID `json:"confirmedService"`
	CandidateService  types.UID `json:"candidateService"`
	ConfirmedWorkload types.UID `json:"confirmedWorkload"`
	CandidateWorkload types.UID `json:"candidateWorkload"`
	// Templates is a digest of the pod templates of the two workloads: a workload that keeps
	// its UID but runs another version is another candidate.
	Templates    string `json:"templates"`
	Destinations string `json:"destinations"`
	// Rule is the match rule of the weighted route.
	Rule string `json:"rule"`
}

// State is what the operator keeps of a promotion.
type State struct {
	Phase Phase `json:"phase"`
	// Identity is the promotion's objects as they were at the start.
	Identity Identity `json:"identity"`
	// Generation is the recovery generation: 1 at the start, one more at each loss and at
	// each removal of an object the state does not bind, so that one generation has at most
	// one weighted object the operator writes. The weights carry it (Promotion.Weights).
	Generation int64 `json:"generation"`
	// WeightedUID is the weighted object of this generation, empty until it is created.
	WeightedUID types.UID `json:"weightedUID,omitempty"`
	// Creating: the operator is creating this generation's object and has not bound it yet.
	Creating bool `json:"creating,omitempty"`
	// Removing is the object of the weighted object's name the operator is deleting.
	Removing types.UID `json:"removing,omitempty"`
	// Verified is the last certified step, -1 before the first; VerifiedGeneration,
	// VerifiedUID and VerifiedVersion name the generation, the object and the version of the
	// object it was certified on.
	Verified           int       `json:"verified"`
	VerifiedGeneration int64     `json:"verifiedGeneration,omitempty"`
	VerifiedUID        types.UID `json:"verifiedUID,omitempty"`
	VerifiedVersion    string    `json:"verifiedVersion,omitempty"`
	// Frozen is the step the start or the recovery brings back before the steps advance:
	// 0 at the start, the last certified step at a loss. -1 in progress.
	Frozen int `json:"frozen"`
	// Losses counts the losses recorded.
	Losses int `json:"losses,omitempty"`
}

// Started is the state of a promotion of the objects id that has not created its weighted
// object yet.
func Started(id Identity) State {
	return State{Phase: PhaseStarting, Identity: id, Generation: 1, Verified: -1, Frozen: 0}
}

// Observation is what the operator read of the weighted object.
type Observation struct {
	// Present: the object exists.
	Present bool
	UID     types.UID
	// Version is the object's resourceVersion.
	Version string
	// Step is the step the object's weights publish for the state's generation, -1 when they
	// are none of its steps.
	Step int
}

// Kind is a decision of the operator.
type Kind string

const (
	// Wait: nothing to do; the last step is certified and the stable route is to move.
	Wait Kind = "Wait"
	// RecordLoss: the bound object is gone, or carries weights the operator did not publish;
	// record the loss.
	RecordLoss Kind = "RecordLoss"
	// Create: record the creation, create the weighted object of this generation at step 0,
	// and bind it by the UID the API server gave it. A creation recorded and never bound,
	// whose object is gone, is a loss: the object may have been stored and served.
	Create Kind = "Create"
	// Publish: write the weights of Step on the bound object.
	Publish Kind = "Publish"
	// Verify: check that every router serves Step of the bound object, then certify it.
	Verify Kind = "Verify"
	// Resume: the frozen step is certified on this generation; the steps advance again.
	Resume Kind = "Resume"
	// Remove: an object of the weighted object's name exists that the state does not bind (a
	// creation whose binding never landed, a late write, anyone's): the operator records the
	// removal, which opens a generation and refuses any binding decided before it, then
	// deletes the object on condition of its UID and resourceVersion. It never binds it, and
	// creates its own.
	Remove Kind = "Remove"
)

// Decision is what the operator does next.
type Decision struct {
	Kind Kind
	Step int
	UID  types.UID
}

func (d Decision) String() string {
	switch d.Kind {
	case Publish, Verify:
		return fmt.Sprintf("%s(%d)", d.Kind, Steps[d.Step])
	case Remove:
		return fmt.Sprintf("%s(%s)", d.Kind, d.UID)
	}
	return string(d.Kind)
}

// certified tells whether the object's step is certified on this generation, object and
// version: any write to the object since, even one that puts the same step back, needs a new
// verification.
func (s State) certified(o Observation) bool {
	return s.Verified == o.Step && s.VerifiedGeneration == s.Generation && s.VerifiedUID == o.UID && s.VerifiedVersion == o.Version
}

// published tells whether the operator could have published step on the bound object: in the
// start and the recovery the object is created at step 0 and only the frozen step is written
// on it, and once the frozen step is certified step 0 is behind; in progress only the step
// right above the certified one is written.
func (s State) published(step int) bool {
	if s.Phase == PhaseProgress {
		return step == s.Verified || step == s.Verified+1
	}
	return step == s.Frozen || (step == 0 && s.VerifiedGeneration != s.Generation)
}

// Next decides the operator's next step from its state and what it read of the weighted
// object, both read at one moment. Each decision is at most one write to the cluster, and the
// state changes only through Lost, Creation, Bound, Discarded, Certified and Resumed.
func Next(s State, o Observation) Decision {
	if s.WeightedUID == "" {
		switch {
		case o.Present:
			return Decision{Kind: Remove, UID: o.UID}
		case s.Creating:
			return Decision{Kind: RecordLoss}
		}
		return Decision{Kind: Create}
	}
	// Only the operator writes the weights, and only the steps it decides: an object that is
	// gone, another object, or weights the operator did not publish mean the published
	// distribution is unknown.
	if !o.Present || o.UID != s.WeightedUID || o.Step < 0 || !s.published(o.Step) {
		return Decision{Kind: RecordLoss}
	}
	switch s.Phase {
	case PhaseStarting, PhaseRecovering:
		if o.Step != s.Frozen {
			return Decision{Kind: Publish, Step: s.Frozen}
		}
		if !s.certified(o) {
			return Decision{Kind: Verify, Step: o.Step}
		}
		return Decision{Kind: Resume}
	default:
		if !s.certified(o) {
			return Decision{Kind: Verify, Step: o.Step}
		}
		if o.Step == last {
			return Decision{Kind: Wait}
		}
		return Decision{Kind: Publish, Step: o.Step + 1}
	}
}

// Lost is the state after a loss: a new generation, no bound object, and the step to bring
// back frozen. A loss in progress freezes the last certified step; a loss during the start or
// a recovery keeps the step it was bringing back.
func (s State) Lost() State {
	n := s
	n.Generation++
	n.WeightedUID, n.Creating = "", false
	n.Losses++
	if s.Phase == PhaseProgress {
		n.Phase = PhaseRecovering
		n.Frozen = s.Verified
	}
	return n
}

// Creation is the state with this generation's creation recorded.
func (s State) Creation() State {
	n := s
	n.Creating = true
	return n
}

// Bound is the state with the object created for this generation bound.
func (s State) Bound(uid types.UID) State {
	n := s
	n.WeightedUID, n.Creating, n.Removing = uid, false, ""
	return n
}

// Discarded is the state with the removal of the unbound object uid recorded: a new
// generation, so that a binding decided before the removal is refused and no object of the
// last generation is ever written again.
func (s State) Discarded(uid types.UID) State {
	n := s
	n.Generation++
	n.Creating, n.Removing = false, uid
	return n
}

// Evidence is what a verification proved: every router serves Step of version Version of
// object UID, read during recovery generation Generation.
type Evidence struct {
	Generation int64
	UID        types.UID
	Version    string
	Step       int
}

// Errors of the decisions.
var (
	// ErrStaleEvidence: the evidence was taken on another generation, object or step than the
	// ones in force.
	ErrStaleEvidence = errors.New("canary: the evidence is not of the generation, object and step in force")
	// ErrStateMoved: the state changed between a decision and its commit; the decision is
	// taken again on the next reconcile.
	ErrStateMoved = errors.New("canary: the state changed since the decision")
)

// Certified is the state with the step the evidence proved certified. It refuses evidence of
// another generation or object than the state's, or of another step than the one the object
// publishes now (o, read after the verification).
func (s State) Certified(e Evidence, o Observation) (State, error) {
	if e.Generation != s.Generation || e.UID != s.WeightedUID || !o.Present || o.UID != e.UID || o.Version != e.Version || o.Step != e.Step {
		return s, fmt.Errorf("%w: evidence %+v, state generation %d and object %q, object read %+v",
			ErrStaleEvidence, e, s.Generation, s.WeightedUID, o)
	}
	n := s
	n.Verified, n.VerifiedGeneration, n.VerifiedUID, n.VerifiedVersion = e.Step, e.Generation, e.UID, e.Version
	return n, nil
}

// Resumed is the state once the frozen step is certified: the steps advance again.
func (s State) Resumed() State {
	n := s
	n.Phase, n.Frozen = PhaseProgress, -1
	return n
}

// commit is the state change next of a decision taken on state decided, applied to the state
// cur read when the change is written. It refuses with ErrStateMoved when cur is not decided:
// another reconcile went on meanwhile, and what next would write may no longer hold.
func commit(decided, cur State, next func(State) (State, error)) (State, error) {
	if cur != decided {
		return cur, fmt.Errorf("%w: decided on %+v, now %+v", ErrStateMoved, decided, cur)
	}
	return next(cur)
}
