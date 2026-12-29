// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"reflect"
	"testing"
)

// canaryShape is a Rollout's canary steps as the weights set and the pauses taken, in order.
func canaryShape(t *testing.T, input RenderInput, app AppManifestInput) (weights []int, pauses []string) {
	t.Helper()
	rollout := buildRollout(scopeFor(t, input), app, 3000)
	for _, step := range rollout.Spec.Strategy.Canary.Steps {
		switch {
		case step.SetWeight != nil:
			weights = append(weights, *step.SetWeight)
		case step.Pause != nil:
			pauses = append(pauses, step.Pause.Duration)
		}
	}
	return weights, pauses
}

// Each plan's pauses render as the plan declares them when the environment scales nothing,
// and a RenderInput that leaves the percentage unset renders the same.
func TestCanaryPausesRenderAsThePlanDeclaresAtAHundredPercent(t *testing.T) {
	for _, tc := range []struct {
		plan    string
		weights []int
		pauses  []string
	}{
		{"starter", []int{50}, []string{"60s"}},
		{"pro", []int{20, 50}, []string{"30s", "60s", "30s"}},
		{"team", []int{10, 30, 60}, []string{"30s", "60s", "30s", "30s"}},
	} {
		for _, percent := range []int{0, 100} {
			input := rolloutBaseInput()
			input.Plan = tc.plan
			input.PrometheusAddress = ""
			input.CanaryPausePercent = percent
			weights, pauses := canaryShape(t, input, input.Apps[0])
			if !reflect.DeepEqual(weights, tc.weights) || !reflect.DeepEqual(pauses, tc.pauses) {
				t.Errorf("plan %s at %d%%: weights %v pauses %v, want %v and %v", tc.plan, percent, weights, pauses, tc.weights, tc.pauses)
			}
		}
	}
}

// A shorter percentage shortens every pause and keeps the steps and their weights; a pause
// never rounds down to nothing.
func TestCanaryPausePercentShortensThePausesAndKeepsTheSteps(t *testing.T) {
	input := rolloutBaseInput()
	input.Plan = "pro"
	input.PrometheusAddress = ""
	input.CanaryPausePercent = 10
	weights, pauses := canaryShape(t, input, input.Apps[0])
	if want := []int{20, 50}; !reflect.DeepEqual(weights, want) {
		t.Errorf("weights %v, want %v", weights, want)
	}
	if want := []string{"3s", "6s", "3s"}; !reflect.DeepEqual(pauses, want) {
		t.Errorf("pauses %v, want %v", pauses, want)
	}

	input.CanaryPausePercent = 1
	if _, pauses := canaryShape(t, input, input.Apps[0]); !reflect.DeepEqual(pauses, []string{"1s", "1s", "1s"}) {
		t.Errorf("at 1%% the pauses are %v, want 1s each", pauses)
	}

	worker := AppManifestInput{Name: "background", Type: "worker", ImageRef: "k3d-loop-runtime-registry:5000/acme/webapp/background@sha256:abc"}
	input.CanaryPausePercent = 10
	if _, pauses := canaryShape(t, input, worker); !reflect.DeepEqual(pauses, []string{"3s"}) {
		t.Errorf("a worker at 10%% pauses %v, want [3s]", pauses)
	}
}
