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
// When the promotion has an analysis, a step the candidate takes traffic in is certified only
// on the success of an AnalysisRun created for it once the routers serve it, bound by its UID
// to that evidence: generation, object, version and step (GAnalysisCurrent, GResultBound). A
// run of another generation, a run the state does not bind, or a result that arrives after the
// object moved certifies nothing. A run that ends Failed or Error stops the promotion for good;
// the compensation is the caller's. A run that ends Inconclusive holds the promotion for an
// administrator (Hold): it neither stops it nor compensates. The operator creates each run
// through the barrier (GAnalysisBarrier).
//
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
	// Steps are the promotion's steps, in percent, comma separated: a promotion goes on only
	// with the steps it started with.
	Steps string `json:"steps,omitempty"`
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
	// Last is the index of the promotion's last step, where the candidate takes every
	// request.
	Last int `json:"last"`
	// Analysis is the analysis of the step the routers were last proven to serve, zero when
	// none is under way. A loss and a certification clear it.
	Analysis Analysis `json:"analysis,omitzero"`
	// Runs counts the AnalysisRuns the promotion asked for, so each one has a name of its
	// own (RunName).
	Runs int64 `json:"runs,omitempty"`
	// Failed is the phase of an AnalysisRun that failed: the promotion stops for good, and
	// what replaces it is the caller's decision.
	Failed string `json:"failed,omitempty"`
	// Held is the analysis that ended Inconclusive and holds the promotion for an
	// administrator, zero when nothing holds it.
	Held Hold `json:"held,omitzero"`
}

// ReasonAnalysisInconclusive is the reason of a hold on an AnalysisRun that ended
// Inconclusive.
const ReasonAnalysisInconclusive = "AnalysisInconclusive"

// Hold is what holds a promotion for an administrator: the reason, the step whose analysis
// ended Inconclusive, the recovery generation it ended in, and the number of its run. While a
// promotion is held the operator asks for no AnalysisRun and publishes no step past the one
// certified; it only recovers a loss of the weighted object. The administrator either aborts,
// which is the caller's cancellation and compensates, or continues, with a new revision of the
// same promotion that names this hold (Promotion.Continue): the hold clears and the held step
// gets a new run.
type Hold struct {
	Reason     string `json:"reason"`
	Step       int    `json:"step"`
	Generation int64  `json:"generation"`
	Run        int64  `json:"run"`
}

// Analysis is the analysis of one step: the evidence that every router serves it, and the
// AnalysisRun that judges it. The step is certified only on the success of that run, and only
// while the object still publishes the step at the version the evidence names.
type Analysis struct {
	Evidence Evidence `json:"evidence"`
	// Run is the number of the AnalysisRun asked for (RunName).
	Run int64 `json:"run"`
	// RunUID is the run the API server created, empty until the operator binds it.
	RunUID types.UID `json:"runUID,omitempty"`
}

// Started is the state of a promotion of the objects id that has not created its weighted
// object yet.
func Started(id Identity, last int) State {
	return State{Phase: PhaseStarting, Identity: id, Generation: 1, Verified: -1, Frozen: 0, Last: last}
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
	// Run is what the operator read of the AnalysisRun the state's analysis names.
	Run RunObservation
	// Continue is the hold the revision the operator applies continues, zero when it
	// continues none (Promotion.Continue).
	Continue Hold
}

// RunObservation is what the operator read of an AnalysisRun.
type RunObservation struct {
	Present bool
	UID     types.UID
	Version string
	// Phase is the run's status.phase, which the Argo analysis controller writes.
	Phase string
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
	// StartAnalysis: create the AnalysisRun the state's analysis names, through the barrier,
	// and bind it by the UID the API server gave it.
	StartAnalysis Kind = "StartAnalysis"
	// AwaitAnalysis: the bound run has no result yet.
	AwaitAnalysis Kind = "AwaitAnalysis"
	// RemoveRun: a run of the analysis's name exists that the state does not bind (a creation
	// whose binding never landed, anyone's): ask for another run, which refuses any binding
	// decided before, then delete this one on condition of its UID and resourceVersion. It is
	// never bound.
	RemoveRun Kind = "RemoveRun"
	// RenewRun: the bound run is gone, or another object holds its name; ask for another run.
	RenewRun Kind = "RenewRun"
	// Certify: the bound run succeeded on the evidence in force; certify the step.
	Certify Kind = "Certify"
	// RecordFailure: the bound run did not succeed; record it, which stops the promotion.
	RecordFailure Kind = "RecordFailure"
	// Stop: an analysis failed; the operator writes nothing more for this promotion.
	Stop Kind = "Stop"
	// RecordHold: the bound run ended Inconclusive; record the hold, which waits for an
	// administrator.
	RecordHold Kind = "RecordHold"
	// Held: the promotion is held; nothing to do until an administrator continues or aborts.
	Held Kind = "Held"
	// Continue: the revision continues the hold in force; clear it and ask for a new run of
	// the held step.
	Continue Kind = "Continue"
)

// Decision is what the operator does next.
type Decision struct {
	Kind Kind
	Step int
	UID  types.UID
}

func (d Decision) String() string {
	switch d.Kind {
	case Publish, Verify, StartAnalysis, AwaitAnalysis, RenewRun, Certify, RecordFailure, RecordHold, Held:
		return fmt.Sprintf("%s(step %d)", d.Kind, d.Step)
	case Remove, RemoveRun:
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
// state changes only through Lost, Creation, Bound, Discarded, Certified, Resumed, Analyzing,
// RunBound, Renewed, FailedWith, HeldOn and Continued. A held promotion decides Continue
// only on a revision that continues its hold, and otherwise only the recovery of a loss.
func Next(s State, o Observation) Decision {
	if s.Failed != "" {
		return Decision{Kind: Stop}
	}
	if s.Held != (Hold{}) {
		if o.Continue == s.Held {
			return Decision{Kind: Continue, Step: s.Held.Step}
		}
		// A held promotion still recovers a loss: it brings the weighted object back to the
		// step certified before the hold. It asks for no run and advances no step.
		if d := s.next(o); recovers(d) {
			return d
		}
		return Decision{Kind: Held, Step: s.Held.Step}
	}
	return s.next(o)
}

// recovers tells whether d is part of the recovery of a loss: recording it, removing an
// object no state binds, creating the generation's object, and publishing the frozen step on
// it. A held promotion publishes nothing else: the held step is not certified, so in progress
// next never publishes the step above it.
func recovers(d Decision) bool {
	switch d.Kind {
	case RecordLoss, Remove, Create, Publish:
		return true
	}
	return false
}

// next is Next for a promotion that is neither stopped nor held.
func (s State) next(o Observation) Decision {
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
			return s.judge(o)
		}
		return Decision{Kind: Resume}
	default:
		if !s.certified(o) {
			return s.judge(o)
		}
		if o.Step == s.Last {
			return Decision{Kind: Wait}
		}
		return Decision{Kind: Publish, Step: o.Step + 1}
	}
}

// Phases of an AnalysisRun, which the Argo analysis controller writes in status.phase.
const (
	RunSuccessful   = "Successful"
	RunFailed       = "Failed"
	RunError        = "Error"
	RunInconclusive = "Inconclusive"
)

// judge decides how the published step o, not certified yet, is certified. Without an
// analysis of exactly this step, in this generation, on this object and version, the routers
// are verified first (Verify), and the verification starts the analysis when the promotion
// has one. With it, only the run the state binds judges the step: a run the state does not
// bind is removed, a bound run that is gone is asked for again, and only its own result
// counts (ApplyDesign.tla: AnalysisMatches under GAnalysisCurrent and GResultBound).
func (s State) judge(o Observation) Decision {
	a := s.Analysis
	if a.Run == 0 || a.Evidence != (Evidence{Generation: s.Generation, UID: o.UID, Version: o.Version, Step: o.Step}) {
		return Decision{Kind: Verify, Step: o.Step}
	}
	r := o.Run
	switch {
	case a.RunUID == "" && r.Present:
		return Decision{Kind: RemoveRun, Step: o.Step, UID: r.UID}
	case a.RunUID == "":
		return Decision{Kind: StartAnalysis, Step: o.Step}
	case !r.Present || r.UID != a.RunUID:
		return Decision{Kind: RenewRun, Step: o.Step}
	case r.Phase == RunSuccessful:
		return Decision{Kind: Certify, Step: o.Step}
	case r.Phase == RunFailed || r.Phase == RunError:
		return Decision{Kind: RecordFailure, Step: o.Step}
	case r.Phase == RunInconclusive:
		return Decision{Kind: RecordHold, Step: o.Step}
	}
	return Decision{Kind: AwaitAnalysis, Step: o.Step}
}

// Analyzing is the state with the analysis of the step the evidence proved served started: a
// new run asked for, judged on that evidence alone. It refuses evidence Certified would
// refuse.
func (s State) Analyzing(e Evidence, o Observation) (State, error) {
	if _, err := s.Certified(e, o); err != nil {
		return s, err
	}
	n := s
	n.Runs++
	n.Analysis = Analysis{Evidence: e, Run: n.Runs}
	return n, nil
}

// RunBound is the state with the run of its analysis bound by the UID the API server gave it.
func (s State) RunBound(uid types.UID) State {
	n := s
	n.Analysis.RunUID = uid
	return n
}

// Renewed is the state with another run asked for the same evidence: a new name, so that a
// binding decided before is refused and the run it replaces never judges the step.
func (s State) Renewed() State {
	n := s
	n.Runs++
	n.Analysis.Run, n.Analysis.RunUID = n.Runs, ""
	return n
}

// FailedWith is the state of a promotion whose analysis ended in phase.
func (s State) FailedWith(phase string) State {
	n := s
	n.Failed = phase
	return n
}

// HeldOn is the state of a promotion held on the run of its analysis, which ended
// Inconclusive.
func (s State) HeldOn() State {
	n := s
	n.Held = Hold{Reason: ReasonAnalysisInconclusive, Step: s.Analysis.Evidence.Step, Generation: s.Analysis.Evidence.Generation, Run: s.Analysis.Run}
	return n
}

// Continued is the state of a held promotion an administrator continued: the hold is
// cleared, and when the held run is still the analysis in force, another run is asked for
// the held step. After a loss the analysis was cleared, and the recovery asks for its own.
func (s State) Continued() State {
	n := s
	if s.Analysis.Run == s.Held.Run {
		n = n.Renewed()
	}
	n.Held = Hold{}
	return n
}

// Lost is the state after a loss: a new generation, no bound object, and the step to bring
// back frozen. A loss in progress freezes the last certified step; a loss during the start or
// a recovery keeps the step it was bringing back.
func (s State) Lost() State {
	n := s
	n.Generation++
	n.WeightedUID, n.Creating = "", false
	n.Analysis = Analysis{}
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
	Generation int64     `json:"generation"`
	UID        types.UID `json:"uid"`
	Version    string    `json:"version"`
	Step       int       `json:"step"`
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
	n.Analysis = Analysis{}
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
