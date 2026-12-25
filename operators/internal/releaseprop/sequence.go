// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package releaseprop generates random sequences of releases of one environment, injects
// faults into the operator's writes, and judges what the cell holds after each release: no
// orphan among the environment's objects, counting every exclusive descendant, and no
// adoption, change or deletion of an object that is not the environment's (§6.2 and §6.4 of
// the operator design, phase 4).
//
// The package knows nothing of the operator that applies a release. A test runs a sequence
// against an operator, lists what the API server holds, and asks Check. Each sequence comes
// from a seed, and the seed is in every description of it, so a failure replays.
package releaseprop

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
)

// Scale is how a component's workload is scaled, as its canonical ScaledObject says.
type Scale string

const (
	// ScaleFixedOne and ScaleFixedTwo keep one or two replicas.
	ScaleFixedOne Scale = "fixed-1"
	ScaleFixedTwo Scale = "fixed-2"
	// ScaleCPU scales between one and two replicas on CPU.
	ScaleCPU Scale = "cpu"
	// ScaleEvent scales between zero and two replicas on an event (a cron window that is
	// never open), so the workload rests at zero.
	ScaleEvent Scale = "event"
)

// Scales are the scale modes a sequence draws from.
var Scales = []Scale{ScaleFixedOne, ScaleFixedTwo, ScaleCPU, ScaleEvent}

// Component is one component of a release.
type Component struct {
	Name string
	// Template names the pod template the workload runs: two components with the same
	// template run the same pods.
	Template string
	Scale    Scale
	// Invalid makes one of the component's objects one the API server refuses (a container
	// port out of range): the release fails at the apply of that object, and the operator
	// must abandon it.
	Invalid bool
}

// Digest is the content of the component: two components with the same digest are the
// same unit, and a revision reuses the root of the earlier one.
func (c Component) Digest() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%t", c.Name, c.Template, c.Scale, c.Invalid)))
	return hex.EncodeToString(sum[:])
}

func (c Component) String() string {
	s := fmt.Sprintf("%s:%s:%s", c.Name, c.Template, c.Scale)
	if c.Invalid {
		s += ":invalid"
	}
	return s
}

// FaultKind is what a fault does to the operator's write it hits.
type FaultKind string

const (
	// FaultRefuse fails the write before it is sent: the API server never sees it.
	FaultRefuse FaultKind = "refuse"
	// FaultLoseAnswer sends the write and loses its answer: the API server may have stored
	// it, and the operator gets an error.
	FaultLoseAnswer FaultKind = "lose-answer"
	// FaultCrashBeforeAnswer sends the write, loses its answer and stops the operator: no
	// later request of that operator reaches the API server. A new operator resumes.
	FaultCrashBeforeAnswer FaultKind = "crash-before-answer"
	// FaultCrashAfterAnswer delivers the write's answer and then stops the operator, so the
	// operator dies between that write and its next one.
	FaultCrashAfterAnswer FaultKind = "crash-after-answer"
)

// FaultKinds are the kinds a sequence draws from.
var FaultKinds = []FaultKind{FaultRefuse, FaultLoseAnswer, FaultCrashBeforeAnswer, FaultCrashAfterAnswer}

// Fault hits the Write-th write the operator sends while it applies one release, counted from
// 1 across every operator that works on the release (a crash does not restart the count).
type Fault struct {
	Write int
	Kind  FaultKind
}

func (f Fault) String() string { return fmt.Sprintf("%s@%d", f.Kind, f.Write) }

// Release is one revision of the environment, with the faults injected while it is applied.
type Release struct {
	Revision   int64
	Components []Component
	Faults     []Fault
	// Taken is the digest of the component whose PodDisruptionBudget a third party already holds in the
	// environment's namespace, under the name the component's own would have (Sequence.Taken):
	// a release with that component fails, and the operator must leave the object alone.
	Taken string
}

// Fails reports whether the release must fail: one of its components is invalid, or collides
// with the third party's object.
func (r Release) Fails() bool {
	return slices.ContainsFunc(r.Components, func(c Component) bool { return c.Invalid || r.collides(c) })
}

func (r Release) collides(c Component) bool { return r.Taken != "" && c.Digest() == r.Taken }

func (r Release) String() string {
	parts := make([]string, 0, len(r.Components))
	for _, c := range r.Components {
		parts = append(parts, c.String())
	}
	faults := make([]string, 0, len(r.Faults))
	for _, f := range r.Faults {
		faults = append(faults, f.String())
	}
	return fmt.Sprintf("r%d[%s] faults[%s]", r.Revision, strings.Join(parts, " "), strings.Join(faults, " "))
}

// Sequence is the releases of one environment, in order, generated from Seed.
type Sequence struct {
	Seed     uint64
	Releases []Release
	// Taken is the component whose PodDisruptionBudget a third party holds in the environment's
	// namespace before the first release, if any (BudgetName names the object).
	Taken *Component
}

func (s Sequence) String() string {
	lines := []string{fmt.Sprintf("seed %d (replay with %s=%d)", s.Seed, SeedEnv, s.Seed)}
	if s.Taken != nil {
		lines = append(lines, fmt.Sprintf("  a third party holds the PodDisruptionBudget of %s", s.Taken))
	}
	for _, r := range s.Releases {
		lines = append(lines, "  "+r.String())
	}
	return strings.Join(lines, "\n")
}

// The environment variables a test of release sequences reads to run other seeds than its own.
const (
	// SeedEnv replays one sequence: a test that reads it runs only the sequence of that seed.
	SeedEnv = "RELEASEPROP_SEED"
	// SequencesEnv is how many sequences to run, from the seed FirstSeedEnv names on.
	SequencesEnv = "RELEASEPROP_SEQUENCES"
	// FirstSeedEnv is the seed of the first sequence SequencesEnv counts.
	FirstSeedEnv = "RELEASEPROP_FIRST_SEED"
)

// Config bounds what Generate draws.
type Config struct {
	// Releases is the length of a sequence.
	Releases int
	// MaxComponents is the most components a release has; every release has at least one.
	MaxComponents int
	// MaxFaults is the most faults a release has.
	MaxFaults int
}

// names are the component names a sequence draws from. A rename is a component that leaves
// under one name while one with its template arrives under another.
var names = []string{"web", "api", "jobs", "web-v2"}

// templates are the pod templates a sequence draws from: few, so contents repeat and the
// roots of earlier revisions are reused.
var templates = []string{"a", "b"}

// Generate draws a sequence from seed. The same seed and config give the same sequence. Each
// release changes the previous one by a few steps: add, remove or rename a component, change
// its template or its scale, or make one invalid. Every fault hits a write the release is sure
// to send (MinWrites), so every fault fires.
func Generate(seed uint64, cfg Config) Sequence {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	seq := Sequence{Seed: seed}
	taken := ""
	if rng.IntN(2) == 0 {
		c := Component{Name: names[rng.IntN(len(names))], Template: templates[rng.IntN(len(templates))], Scale: Scales[rng.IntN(len(Scales))]}
		seq.Taken, taken = &c, c.Digest()
	}
	var current []Component
	var active []Component
	for i := range cfg.Releases {
		next := mutate(rng, current, cfg.MaxComponents)
		r := Release{Revision: int64(i + 1), Components: next, Taken: taken}
		bound := MinWrites(active, r)
		n := rng.IntN(cfg.MaxFaults + 1)
		writes := rng.Perm(bound)
		for j := 0; j < n && j < len(writes); j++ {
			r.Faults = append(r.Faults, Fault{Write: writes[j] + 1, Kind: FaultKinds[rng.IntN(len(FaultKinds))]})
		}
		slices.SortFunc(r.Faults, func(a, b Fault) int { return a.Write - b.Write })
		seq.Releases = append(seq.Releases, r)
		if !r.Fails() {
			active = r.Components
			current = r.Components
		} else {
			// The next release starts again from what serves, as the API would after a failure.
			current = active
		}
	}
	return seq
}

// mutate returns the components of the next release: a copy of current changed by one to
// three steps, sorted by name, with at least one component.
func mutate(rng *rand.Rand, current []Component, maxComponents int) []Component {
	next := slices.Clone(current)
	for i := range next {
		next[i].Invalid = false
	}
	steps := 1 + rng.IntN(3)
	for range steps {
		switch op := rng.IntN(6); {
		case len(next) == 0 || op == 0 && len(next) < maxComponents:
			if c, ok := fresh(rng, next); ok {
				next = append(next, c)
			}
		case op == 1 && len(next) > 1:
			k := rng.IntN(len(next))
			next = slices.Delete(next, k, k+1)
		case op == 2:
			k := rng.IntN(len(next))
			if c, ok := fresh(rng, next); ok {
				next[k].Name = c.Name
			}
		case op == 3:
			k := rng.IntN(len(next))
			next[k].Template = templates[rng.IntN(len(templates))]
		case op == 4:
			k := rng.IntN(len(next))
			next[k].Scale = Scales[rng.IntN(len(Scales))]
		default:
			k := rng.IntN(len(next))
			next[k].Invalid = rng.IntN(3) == 0
		}
	}
	slices.SortFunc(next, func(a, b Component) int { return strings.Compare(a.Name, b.Name) })
	return next
}

// fresh draws a component whose name none of taken has.
func fresh(rng *rand.Rand, taken []Component) (Component, bool) {
	var free []string
	for _, n := range names {
		if !slices.ContainsFunc(taken, func(c Component) bool { return c.Name == n }) {
			free = append(free, n)
		}
	}
	if len(free) == 0 {
		return Component{}, false
	}
	return Component{
		Name:     free[rng.IntN(len(free))],
		Template: templates[rng.IntN(len(templates))],
		Scale:    Scales[rng.IntN(len(Scales))],
	}, true
}

// ObjectsPerComponent is the number of objects each component's root holds (Objects).
var ObjectsPerComponent = len(producers)

// MinWrites is a lower bound on the writes an operator sends to apply r over active, the
// components of the release that serves: the record's preparation; for each component that
// reuses no root, its root's CREATE, the record of its UID and the CREATE of each object up to
// the first invalid or taken one; the record's confirmation or abandonment; and, for each root
// retired, the record of its retirement and of its end.
func MinWrites(active []Component, r Release) int {
	reused := func(c Component) bool {
		return slices.ContainsFunc(active, func(a Component) bool { return a.Digest() == c.Digest() })
	}
	n := 1
	for _, c := range r.Components {
		if reused(c) {
			continue
		}
		n += 2
		if c.Invalid {
			n += InvalidAt
			break
		}
		if r.collides(c) {
			n += CollisionAt
			break
		}
		n += ObjectsPerComponent
	}
	n++
	retired := 0
	if r.Fails() {
		// Every root the candidate prepared is retired; Prepare records them all at once.
		for _, c := range r.Components {
			if !reused(c) {
				retired++
			}
		}
	} else {
		for _, a := range active {
			if !slices.ContainsFunc(r.Components, func(c Component) bool { return c.Digest() == a.Digest() }) {
				retired++
			}
		}
	}
	return n + 2*retired
}

// Expected is what serves after each release of s: the components of the last release that
// did not fail, nil before the first.
func Expected(s Sequence) [][]Component {
	out := make([][]Component, len(s.Releases))
	var active []Component
	for i, r := range s.Releases {
		if !r.Fails() {
			active = r.Components
		}
		out[i] = active
	}
	return out
}
