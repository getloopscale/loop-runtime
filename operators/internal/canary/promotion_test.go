// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package canary

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

// sharedSnapshot reads a snapshot the API's renderer writes into its shared fixtures.
func sharedSnapshot(t *testing.T, name string) celldelivery.Snapshot {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "api", "internal", "manifests", "testdata", "cell-snapshot", name))
	if err != nil {
		t.Fatal(err)
	}
	s, err := celldelivery.ParseSnapshot(raw)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

// canaryRoots are the names of the canary roots of s.
func canaryRoots(s celldelivery.Snapshot) []string {
	var out []string
	for _, r := range s.Roots {
		if r.Unit == loopruntimev1.OwnershipUnitCanary {
			out = append(out, r.Name)
		}
	}
	return out
}

// The promotion of each canary of the API's snapshots runs the canary root's steps and the spec
// of its AnalysisTemplate, and the run of a step names the candidate's Service as Traefik names
// it, in the argument the template leaves to the operator.
func TestPromotionRunsTheStepsAndAnalysisOfTheSnapshot(t *testing.T) {
	for _, fixture := range []string{"canary-manual.json", "canary-autoscaled.json", "canary-mixed.json"} {
		s := sharedSnapshot(t, fixture)
		roots := canaryRoots(s)
		if len(roots) == 0 {
			t.Fatalf("%s holds no canary", fixture)
		}
		for _, root := range roots {
			steps, analysis, err := FromSnapshot(s, root)
			if err != nil {
				t.Fatalf("%s %s: %v", fixture, root, err)
			}
			for _, r := range s.Roots {
				if r.Name == root && !slices.Equal(steps, r.Steps) {
					t.Errorf("%s %s: steps %v, the root's are %v", fixture, root, steps, r.Steps)
				}
			}
			if analysis == nil {
				t.Fatalf("%s %s: no analysis read from the AnalysisTemplate", fixture, root)
			}
			c := &Canary{Promotion: Promotion{Namespace: "ns-1", Name: root, Candidate: "web-r2", Port: 8080, Steps: steps, Analysis: analysis}}
			r, err := c.newRun(1)
			if err != nil {
				t.Fatalf("%s %s: the run: %v", fixture, root, err)
			}
			args, _, _ := unstructured.NestedSlice(r.Object, "spec", "args")
			var value any
			for _, a := range args {
				if m := a.(map[string]any); m["name"] == CandidateServiceArg {
					value = m["value"]
				}
			}
			if value != "ns-1-web-r2-8080@kubernetescrd" {
				t.Errorf("%s %s: the run's %s is %v, want the candidate's Traefik service", fixture, root, CandidateServiceArg, value)
			}
			metrics, _, _ := unstructured.NestedSlice(r.Object, "spec", "metrics")
			if len(metrics) == 0 {
				t.Errorf("%s %s: the run has no metrics", fixture, root)
			}
		}
	}
}

// A snapshot without a canary root of that name, or a root that is no canary, makes no
// promotion.
func TestPromotionOfAnotherRootIsRefused(t *testing.T) {
	s := sharedSnapshot(t, "canary-manual.json")
	roots := []string{"no-such-root"}
	for _, r := range s.Roots {
		if r.Unit != loopruntimev1.OwnershipUnitCanary {
			roots = append(roots, r.Name)
		}
	}
	for _, root := range roots {
		if _, _, err := FromSnapshot(s, root); !errors.Is(err, ErrInvalidPromotion) {
			t.Errorf("root %s: %v, want %v", root, err, ErrInvalidPromotion)
		}
	}
}

// The run of a step fills only the argument left to the operator: an analysis that sets it
// itself, or leaves another argument without a value, makes no run.
func TestAnalysisArgumentsTheOperatorCannotFillAreRefused(t *testing.T) {
	for name, args := range map[string][]any{
		"another argument without a value":  {map[string]any{"name": CandidateServiceArg}, map[string]any{"name": "threshold"}},
		"the candidate set by the template": {map[string]any{"name": CandidateServiceArg, "value": "elsewhere@kubernetescrd"}},
		"an argument that is not an object": {"traefik-service"},
	} {
		p := Promotion{Namespace: "ns", Name: "web", Candidate: "c", Port: 80, Steps: testSteps,
			Analysis: map[string]any{"args": args, "metrics": []any{}}}
		if _, err := p.runSpec(); !errors.Is(err, ErrInvalidPromotion) {
			t.Errorf("%s: %v, want %v", name, err, ErrInvalidPromotion)
		}
	}
	p := Promotion{Namespace: "ns", Name: "web", Candidate: "c", Port: 80, Steps: testSteps,
		Analysis: map[string]any{"args": []any{map[string]any{"name": CandidateServiceArg}, map[string]any{"name": "threshold", "value": "0.9"}}}}
	if _, err := p.runSpec(); err != nil {
		t.Errorf("an argument with its value: %v", err)
	}
	if args := p.Analysis["args"].([]any); len(args[0].(map[string]any)) != 1 {
		t.Errorf("the run's spec wrote into the promotion's analysis: %v", args)
	}
}

// Steps that do not go strictly up from 0 to 100 start no promotion.
func TestPromotionWithInvalidStepsIsRefused(t *testing.T) {
	for _, steps := range [][]int64{nil, {100}, {0, 50}, {20, 100}, {0, 50, 50, 100}, {0, 60, 40, 100}} {
		f := newFakeCluster(t)
		c := &Canary{Promotion: Promotion{Namespace: "app", Name: "web", Confirmed: "srv-r1", Candidate: "srv-r2", Port: 80, Steps: steps}, cluster: f}
		if err := c.Start(context.Background()); !errors.Is(err, ErrInvalidPromotion) || f.st != nil {
			t.Errorf("steps %v: start returned %v with state %v, want %v and nothing recorded", steps, err, f.st, ErrInvalidPromotion)
		}
	}
}

// The promotion's steps drive its weights: a promotion of 0, 10 and 100 publishes and
// certifies 10, then 100, and never a step of another promotion.
func TestPromotionRunsItsOwnSteps(t *testing.T) {
	f := newFakeCluster(t)
	c := &Canary{Promotion: Promotion{Namespace: "app", Name: "web", Confirmed: "srv-r1", Candidate: "srv-r2", Port: 80, Steps: []int64{0, 10, 100}}, cluster: f}
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	var seen []int64
	for i := 0; i < 40 && !(f.st.Verified == 2 && f.st.VerifiedGeneration == f.st.Generation); i++ {
		if _, err := c.Reconcile(context.Background()); err != nil && !errors.Is(err, ErrNotServed) {
			t.Fatal(err)
		}
		f.propagate(c)
		if f.obj != nil {
			w, _, _ := unstructured.NestedSlice(f.obj.Object, "spec", "weighted", "services")
			cand := w[1].(map[string]any)["weight"].(int64) / f.st.Generation
			if len(seen) == 0 || seen[len(seen)-1] != cand {
				seen = append(seen, cand)
			}
		}
	}
	if !slices.Equal(seen, []int64{0, 10, 100}) || f.st.Last != 2 {
		t.Fatalf("the promotion published %v with last %d, want 0, 10, 100", seen, f.st.Last)
	}
}

// A promotion goes on only with the steps it started with: a new process that runs it with
// other steps stops before any write, as for any other change of its objects.
func TestPromotionGoesOnOnlyWithTheStepsItStartedWith(t *testing.T) {
	c, f := fakeCanary(t)
	run(t, c, f, certified(1))
	for _, steps := range [][]int64{{0, 50, 100}, {0, 30, 60, 100}, {0, 10, 20, 30, 100}} {
		next := other(c)
		next.Promotion.Steps = steps
		writes, before := len(f.writes), *f.st
		if _, err := next.Reconcile(context.Background()); !errors.Is(err, ErrIdentityChanged) {
			t.Errorf("steps %v: the reconcile returned %v, want %v", steps, err, ErrIdentityChanged)
		}
		if len(f.writes) != writes || *f.st != before {
			t.Errorf("steps %v: the reconcile wrote %v", steps, f.writes[writes:])
		}
	}
	if got := (Promotion{Steps: testSteps}).stepsKey(); got != "0,20,50,100" || strings.Contains(got, " ") {
		t.Errorf("the identity records the steps as %q", got)
	}
}
