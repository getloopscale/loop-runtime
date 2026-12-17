// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"context"
	"errors"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// podPriority is the part of a rendered workload these tests read.
type podPriority struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				PriorityClassName string `json:"priorityClassName"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

func priorityClassesOf(t *testing.T, rendered string) map[string]string {
	t.Helper()
	classes := map[string]string{}
	for _, doc := range strings.Split(rendered, "\n---\n") {
		var w podPriority
		if err := yaml.Unmarshal([]byte(doc), &w); err != nil {
			t.Fatalf("parse manifest: %v", err)
		}
		if w.Kind == "Rollout" || w.Kind == "Deployment" {
			classes[w.Kind+"/"+w.Metadata.Name] = w.Spec.Template.Spec.PriorityClassName
		}
	}
	return classes
}

func priorityInput(plan string, progressive bool) RenderInput {
	return RenderInput{
		TenantID: "tn-p", ProjectID: "shop", Environment: "production", BuildID: "build-p",
		BaseDomain: "apps.example.test", ClusterIssuerName: "letsencrypt", ProgressiveDelivery: progressive,
		Plan: plan,
		Apps: []AppManifestInput{
			{Name: "api", Type: "server", Port: 8080, Replicas: 2, ImageRef: "registry.example.test/app@sha256:" + strings.Repeat("a", 64)},
			{Name: "jobs", Type: "worker", Replicas: 1, ImageRef: "registry.example.test/jobs@sha256:" + strings.Repeat("b", 64)},
		},
	}
}

// An app's pods run at the priority its tenant's plan buys, so under node pressure the
// scheduler keeps a paid app before a free one (getloopscale/loop-runtime#682). Every
// workload kind the renderer emits carries it.
func TestRender_AppPodsRunAtThePriorityOfThePlan(t *testing.T) {
	cases := map[string]string{
		"starter":    "loop-runtime-tenant-starter",
		"pro":        "loop-runtime-tenant-growth",
		"team":       "loop-runtime-tenant-growth",
		"enterprise": "loop-runtime-tenant-enterprise",
	}
	for plan, want := range cases {
		for _, progressive := range []bool{true, false} {
			rendered, err := Render(priorityInput(plan, progressive))
			if err != nil {
				t.Fatalf("Render(plan %s, progressive %v): %v", plan, progressive, err)
			}
			classes := priorityClassesOf(t, rendered)
			if len(classes) != 2 {
				t.Fatalf("plan %s, progressive %v: %d workloads rendered, want 2: %v", plan, progressive, len(classes), classes)
			}
			for workload, got := range classes {
				if got != want {
					t.Errorf("plan %s, progressive %v: %s priorityClassName = %q, want %q", plan, progressive, workload, got, want)
				}
			}
		}
	}
}

// A caller that forgot the plan would render its tenant as starter, and the next render
// with the plan would move the app to another class and restart it. Render refuses instead.
func TestRender_RefusesAnInputWithoutAPlan(t *testing.T) {
	if _, err := Render(priorityInput("", true)); err == nil {
		t.Fatal("Render without a plan succeeded; every caller must resolve it with ResolvePlan")
	}
}

type planAnswer struct {
	plan string
	err  error
}

func (a planAnswer) GetTenantPlan(context.Context, string) (string, error) { return a.plan, a.err }

func TestResolvePlan(t *testing.T) {
	ctx := context.Background()
	if got, err := ResolvePlan(ctx, planAnswer{plan: "pro"}, "tn-p"); err != nil || got != "pro" {
		t.Errorf("a pro subscription resolves to %q, %v; want pro", got, err)
	}
	// No active subscription is the onboarding state, which is starter.
	if got, err := ResolvePlan(ctx, planAnswer{}, "tn-p"); err != nil || got != "starter" {
		t.Errorf("no subscription resolves to %q, %v; want starter", got, err)
	}
	// A failed lookup is not starter: rendering it would move a paid app to the starter class.
	lookupErr := errors.New("connection refused")
	if got, err := ResolvePlan(ctx, planAnswer{err: lookupErr}, "tn-p"); !errors.Is(err, lookupErr) {
		t.Errorf("a failed lookup resolves to %q, %v; want the lookup error", got, err)
	}
	if _, err := ResolvePlan(ctx, nil, "tn-p"); err == nil {
		t.Error("ResolvePlan without a plan source succeeded")
	}
}
