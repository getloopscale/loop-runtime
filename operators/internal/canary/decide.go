// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package canary promotes a server from its confirmed Deployment to its candidate by steps,
// through a TraefikService that weighs the two Services. The operator is the only writer of
// the weights. A route of lower priority leads straight to the confirmed Service, so the
// served path never depends on the weighted object.
//
// The steps follow the canary of formal/delivery/ApplyDesign.tla. The operator publishes a
// step, verifies that every router serves it, certifies it, and only then publishes the next
// one (GPublishBeforeAdvance). When the weighted object disappears, or its weights are not a
// step, the operator records a loss: it freezes the last certified step and opens a new
// recovery generation. The recovery recreates the object at the first step (all traffic to
// the confirmed Service), certifies it, publishes the frozen step again, and resumes only
// once that step is certified on the recovery generation in force and on the recreated
// object (GResumeExact). Evidence names the generation, the object and the step it was taken
// on, and certifies nothing else (GInvalidateOnLoss): a loss in the middle of a recovery
// opens another generation, and evidence of the last one is void.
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
	// PhaseProgress: the steps advance, each certified before the next.
	PhaseProgress Phase = "Progress"
	// PhaseRecovering: the weighted object was lost; the recovery brings back the frozen step.
	PhaseRecovering Phase = "Recovering"
	// PhaseFull: the last step is certified.
	PhaseFull Phase = "Full"
)

// State is what the operator keeps of a promotion.
type State struct {
	Phase Phase `json:"phase"`
	// Generation is the recovery generation: 1 at the start, one more at each loss.
	Generation int64 `json:"generation"`
	// WeightedUID is the weighted object of this generation, empty until it is bound.
	WeightedUID types.UID `json:"weightedUID,omitempty"`
	// Verified is the last certified step, -1 before the first; VerifiedGeneration and
	// VerifiedUID name the generation and the object it was certified on.
	Verified           int       `json:"verified"`
	VerifiedGeneration int64     `json:"verifiedGeneration,omitempty"`
	VerifiedUID        types.UID `json:"verifiedUID,omitempty"`
	// Frozen is the step the start or the recovery brings back before the steps advance:
	// 0 at the start, the last certified step at a loss. -1 in progress.
	Frozen int `json:"frozen"`
	// Losses counts the losses recorded.
	Losses int `json:"losses,omitempty"`
}

// Started is the state of a promotion that has not created its weighted object yet.
func Started() State {
	return State{Phase: PhaseStarting, Generation: 1, Verified: -1, Frozen: 0}
}

// Observation is what the operator read of the weighted object.
type Observation struct {
	// Present: the object exists.
	Present bool
	UID     types.UID
	// CreatedFor is the recovery generation the object was created for, as its annotation
	// says; 0 when it says none.
	CreatedFor int64
	// Step is the step the object's weights publish, -1 when they are none of the steps.
	Step int
}

// Kind is a decision of the operator.
type Kind string

const (
	// Wait: nothing to do (the promotion is full).
	Wait Kind = "Wait"
	// RecordLoss: the bound object is gone or tampered with; record the loss.
	RecordLoss Kind = "RecordLoss"
	// Create: create the weighted object of this generation at step 0.
	Create Kind = "Create"
	// Bind: bind the object created for this generation.
	Bind Kind = "Bind"
	// Publish: write the weights of Step on the bound object.
	Publish Kind = "Publish"
	// Verify: check that every router serves Step of the bound object, then certify it.
	Verify Kind = "Verify"
	// Resume: the frozen step is certified on this generation; the steps advance again.
	Resume Kind = "Resume"
	// Complete: the last step is certified.
	Complete Kind = "Complete"
	// Remove: an object of the weighted object's name exists that this generation did not
	// create, or whose weights are no longer step 0; the operator deletes it on condition of
	// its UID and resourceVersion, never binds it, and creates its own.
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
	case Bind:
		return fmt.Sprintf("%s(%s)", d.Kind, d.UID)
	}
	return string(d.Kind)
}

// certified tells whether the object's step is certified on this generation and object.
func (s State) certified(o Observation) bool {
	return s.Verified == o.Step && s.VerifiedGeneration == s.Generation && s.VerifiedUID == o.UID
}

// Next decides the operator's next step from its state and what it read of the weighted
// object. Each decision is one write, and the state changes only through Lost, Bound,
// Certified, Resumed and Completed.
func Next(s State, o Observation) Decision {
	if s.Phase == PhaseFull {
		return Decision{Kind: Wait}
	}
	if s.WeightedUID == "" {
		switch {
		case !o.Present:
			return Decision{Kind: Create}
		case o.CreatedFor == s.Generation && o.Step == 0:
			return Decision{Kind: Bind, UID: o.UID}
		default:
			return Decision{Kind: Remove, UID: o.UID}
		}
	}
	// Only the operator writes the weights, and only steps: an object that is gone, another
	// object, or weights that are no step mean the published distribution is unknown.
	if !o.Present || o.UID != s.WeightedUID || o.Step < 0 {
		return Decision{Kind: RecordLoss}
	}
	if !s.certified(o) {
		return Decision{Kind: Verify, Step: o.Step}
	}
	switch s.Phase {
	case PhaseStarting, PhaseRecovering:
		if o.Step != s.Frozen {
			return Decision{Kind: Publish, Step: s.Frozen}
		}
		return Decision{Kind: Resume}
	default:
		if o.Step == last {
			return Decision{Kind: Complete}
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
	n.WeightedUID = ""
	n.Losses++
	if s.Phase == PhaseProgress {
		n.Phase = PhaseRecovering
		n.Frozen = s.Verified
	}
	return n
}

// Bound is the state with the object created for this generation bound.
func (s State) Bound(uid types.UID) State {
	n := s
	n.WeightedUID = uid
	return n
}

// Evidence is what a verification proved: every router serves Step of object UID, read
// during recovery generation Generation.
type Evidence struct {
	Generation int64
	UID        types.UID
	Step       int
}

// ErrStaleEvidence: the evidence was taken on another generation, object or step than the
// ones in force.
var ErrStaleEvidence = errors.New("canary: the evidence is not of the generation, object and step in force")

// Certified is the state with the step the evidence proved certified. It refuses evidence of
// another generation or object than the state's, or of another step than the one the object
// publishes now (o, read after the verification).
func (s State) Certified(e Evidence, o Observation) (State, error) {
	if e.Generation != s.Generation || e.UID != s.WeightedUID || !o.Present || o.UID != e.UID || o.Step != e.Step {
		return s, fmt.Errorf("%w: evidence %+v, state generation %d and object %q, object read %+v",
			ErrStaleEvidence, e, s.Generation, s.WeightedUID, o)
	}
	n := s
	n.Verified, n.VerifiedGeneration, n.VerifiedUID = e.Step, e.Generation, e.UID
	return n, nil
}

// Resumed is the state once the frozen step is certified: the steps advance again.
func (s State) Resumed() State {
	n := s
	n.Phase, n.Frozen = PhaseProgress, -1
	return n
}

// Completed is the state once the last step is certified.
func (s State) Completed() State {
	n := s
	n.Phase = PhaseFull
	return n
}
