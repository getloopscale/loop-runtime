// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deploycontracts

import (
	"reflect"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/descriptor"
)

func convertDescriptor(t *testing.T, content string) []AppSpec {
	t.Helper()
	d, err := descriptor.Parse([]byte(content))
	if err != nil {
		t.Fatalf("descriptor.Parse: %v", err)
	}
	return ConvertDescriptorApps(d.Apps)
}

// Every field the descriptor declares reaches the AppSpec the build is
// submitted with, as written.
func TestConvertDescriptorAppsCarriesEveryField(t *testing.T) {
	got := convertDescriptor(t, `apps:
  web:
    runtime: node
    start: npm start
    type: server
    path: apps/web
    port: 3000
    healthcheck: /ready
    autoscaling: {min: 2, max: 5, targetCPU: 70}
    secrets: [API_KEY]
`)
	want := []AppSpec{{
		Name: "web", Type: "server", Runtime: "node", Path: "apps/web", Port: 3000, Start: "npm start",
		HealthPath: "/ready", Secrets: []string{"API_KEY"}, Autoscaling: &AppAutoscalingSpec{MinReplicas: 2, MaxReplicas: 5, TargetCPU: 70},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

// A server that declares no port listens on 8080, the port the CLI and the
// manifest default to; it never reaches the renderer as 0, which renders 3000.
func TestConvertDescriptorAppsGivesAServerThePortTheCLIGives(t *testing.T) {
	got := convertDescriptor(t, "apps:\n  web:\n    runtime: node\n    start: node server.js\n  jobs:\n    runtime: python\n    start: python jobs.py\n    type: worker\n")
	want := []AppSpec{
		{Name: "jobs", Type: "worker", Runtime: "python", Path: ".", Start: "python jobs.py", HealthPath: "/health", Replicas: 1, Secrets: []string{}},
		{Name: "web", Type: "server", Runtime: "node", Path: ".", Port: 8080, Start: "node server.js", HealthPath: "/health", Replicas: 1, Secrets: []string{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

// An app with autoscaling carries no fixed replica count, so SubmitBuild does
// not read the two as ambiguous.
func TestConvertDescriptorAppsLeavesReplicasOutOfAnAutoscaledApp(t *testing.T) {
	got := convertDescriptor(t, "apps:\n  web:\n    runtime: node\n    start: node server.js\n    autoscaling: {}\n")
	if got[0].Replicas != 0 {
		t.Errorf("Replicas = %d, want 0 beside autoscaling", got[0].Replicas)
	}
	if want := (&AppAutoscalingSpec{MinReplicas: 1, MaxReplicas: 3, TargetCPU: 80}); !reflect.DeepEqual(got[0].Autoscaling, want) {
		t.Errorf("Autoscaling = %+v, want the defaults %+v", got[0].Autoscaling, want)
	}
}
