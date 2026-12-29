// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"strings"
	"testing"

	forge "github.com/getloopscale/argo-workflows-go"
)

// Task phases as Argo reports them; a task that never ran because a dependency failed is
// Omitted.
const (
	phaseSucceeded = "Succeeded"
	phaseFailed    = "Failed"
	phaseOmitted   = "Omitted"
)

// argoDAGPhase grades a DAG the way Argo Workflows v4.0.3 does
// (workflow/controller/dag.go, assessDAGPhase, lines 134-224): the phase comes from the
// DAG's target tasks, its leaves when Target is empty. A target that did not run inherits
// the phase of the branch above it, Failed taking precedence, and a target whose
// continueOn covers that phase does not fail the DAG. phases holds every task's phase;
// a task missing from it Succeeded.
func argoDAGPhase(dag *forge.DAG, phases map[string]string) string {
	phaseOf := func(name string) string {
		if p, ok := phases[name]; ok {
			return p
		}
		return phaseSucceeded
	}
	children := map[string][]string{}
	isDependency := map[string]bool{}
	var roots []string
	for _, task := range dag.Tasks {
		if len(task.Dependencies) == 0 {
			roots = append(roots, task.Name)
		}
		for _, dep := range task.Dependencies {
			children[dep] = append(children[dep], task.Name)
			isDependency[dep] = true
		}
	}
	targets := strings.Fields(dag.Target)
	if len(targets) == 0 {
		for _, task := range dag.Tasks {
			if !isDependency[task.Name] {
				targets = append(targets, task.Name)
			}
		}
	}
	targetPhase := map[string]string{}
	for _, name := range targets {
		targetPhase[name] = ""
	}
	type queued struct{ name, branch string }
	seen := map[queued]bool{}
	var queue []queued
	for _, root := range roots {
		queue = append(queue, queued{root, phaseSucceeded})
	}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if seen[current] {
			continue
		}
		seen[current] = true
		branch := current.branch
		if p := phaseOf(current.name); p != phaseOmitted {
			branch = p
		}
		if previous, isTarget := targetPhase[current.name]; isTarget && previous != phaseFailed {
			targetPhase[current.name] = branch
		}
		for _, child := range children[current.name] {
			queue = append(queue, queued{child, branch})
		}
	}
	for _, name := range targets {
		if targetPhase[name] != phaseFailed {
			continue
		}
		if task := findTaskOpt(dag, name); task != nil && task.ContinueOn != nil && task.ContinueOn.Failed {
			continue
		}
		return phaseFailed
	}
	return phaseSucceeded
}

// The defect of getloopscale/loop-runtime#1019: the build-image step failed on every
// retry, the sign and SBOM steps after it were omitted, and the Workflow was Succeeded,
// because the DAG's only leaf, the SBOM step, tolerates failure.
func TestABuildWhoseImageStepFailsIsAFailedWorkflow(t *testing.T) {
	for name, attest := range map[string]bool{"without attestation": false, "with attestation": true} {
		t.Run(name, func(t *testing.T) {
			params := testInfraParams()
			params.CosignAttestEnabled = attest
			wf, err := NewWorkflowBuilder(params).Build(testSpec())
			if err != nil {
				t.Fatal(err)
			}
			dag := findDAG(t, wf, "build-pipeline")
			phases := map[string]string{"build-image-api": phaseFailed, "sign-image-api": phaseOmitted, "sbom-api": phaseOmitted, "attest-image-api": phaseOmitted}

			if got := argoDAGPhase(dag, phases); got != phaseFailed {
				t.Fatalf("the Workflow of a build whose image step failed is %s, want Failed", got)
			}
		})
	}
}

// The SBOM step of an attested build is best effort: its own failure leaves the build
// Succeeded, with the attestation omitted after it.
func TestABuildWhoseSBOMStepFailsStillSucceeds(t *testing.T) {
	wf, err := NewWorkflowBuilder(attestParams()).Build(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	dag := findDAG(t, wf, "build-pipeline")

	if got := argoDAGPhase(dag, map[string]string{"sbom-api": phaseFailed}); got != phaseSucceeded {
		t.Fatalf("a build whose SBOM step failed is %s, want Succeeded", got)
	}
	if got := argoDAGPhase(dag, map[string]string{}); got != phaseSucceeded {
		t.Fatalf("a build whose steps all succeeded is %s", got)
	}
}

// A cache that was not saved leaves the build Succeeded.
func TestABuildWhoseCacheSaveFailsStillSucceeds(t *testing.T) {
	wf, err := NewWorkflowBuilder(testInfraParams()).Build(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	dag := findDAG(t, wf, "build-pipeline")

	if got := argoDAGPhase(dag, map[string]string{"save-cache": phaseFailed}); got != phaseSucceeded {
		t.Fatalf("a build whose cache save failed is %s, want Succeeded", got)
	}
}

// Every other step fails the build: the clone, the Dockerfile and the signature.
func TestABuildWhoseRequiredStepFailsIsAFailedWorkflow(t *testing.T) {
	wf, err := NewWorkflowBuilder(testInfraParams()).Build(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	dag := findDAG(t, wf, "build-pipeline")
	for _, task := range dag.Tasks {
		if task.ContinueOn != nil {
			continue
		}
		phases := map[string]string{task.Name: phaseFailed}
		omitDescendants(dag, task.Name, phases)
		if got := argoDAGPhase(dag, phases); got != phaseFailed {
			t.Errorf("a build whose %s step failed is %s, want Failed", task.Name, got)
		}
	}
}

// omitDescendants marks every task after failed as Omitted, as Argo does.
func omitDescendants(dag *forge.DAG, failed string, phases map[string]string) {
	for _, task := range dag.Tasks {
		for _, dep := range task.Dependencies {
			if dep == failed {
				if _, set := phases[task.Name]; !set {
					phases[task.Name] = phaseOmitted
					omitDescendants(dag, task.Name, phases)
				}
			}
		}
	}
}
