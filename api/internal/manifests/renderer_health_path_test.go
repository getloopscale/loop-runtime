// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// renderedAppContainer returns the first container of the workload the
// renderer emitted: a Deployment, or a Rollout under progressive delivery.
func renderedAppContainer(t *testing.T, rendered string) k8sContainer {
	t.Helper()
	for _, doc := range strings.Split(rendered, "\n---\n") {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &head); err != nil {
			continue
		}
		if head.Kind != "Deployment" && head.Kind != "Rollout" {
			continue
		}
		var workload struct {
			Spec struct {
				Template k8sPodTemplateSpec `json:"template"`
			} `json:"spec"`
		}
		if err := sigsyaml.Unmarshal([]byte(doc), &workload); err != nil {
			t.Fatalf("parse %s: %v", head.Kind, err)
		}
		if len(workload.Spec.Template.Spec.Containers) == 0 {
			t.Fatalf("%s has no containers", head.Kind)
		}
		return workload.Spec.Template.Spec.Containers[0]
	}
	t.Fatal("no Deployment or Rollout in the rendered output")
	return k8sContainer{}
}

// An app whose services.json declares `healthcheck: /` and answers only GET /
// must be probed on /, or it never becomes ready and every deploy of it fails
// (#404). An app that declares nothing keeps the /health default.
func TestRender_ProbesRequestTheDeclaredHealthPath(t *testing.T) {
	cases := []struct {
		name        string
		healthPath  string
		progressive bool
		want        string
	}{
		{"declared root, Deployment", "/", false, "/"},
		{"declared root, Rollout", "/", true, "/"},
		{"declared nested path, Deployment", "/api/ping", false, "/api/ping"},
		{"none declared, Deployment", "", false, "/health"},
		{"none declared, Rollout", "", true, "/health"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := baseInput()
			input.ProgressiveDelivery = tc.progressive
			input.PrometheusAddress = "http://prometheus.test:9090"
			input.Apps = []AppManifestInput{{
				Name: "web", Type: "server", Port: 3000,
				ImageRef: "reg:5000/acme/webapp/web@sha256:abc", HealthPath: tc.healthPath,
			}}

			c := renderedAppContainer(t, mustRender(t, input))

			probes := map[string]*k8sProbe{"startup": c.StartupProbe, "readiness": c.ReadinessProbe, "liveness": c.LivenessProbe}
			for kind, p := range probes {
				if p == nil {
					t.Fatalf("%s probe missing on a server app", kind)
				}
				if p.HTTPGet.Path != tc.want {
					t.Errorf("%s probe path = %q, want %q", kind, p.HTTPGet.Path, tc.want)
				}
				if p.HTTPGet.Port != 3000 {
					t.Errorf("%s probe port = %d, want the app port 3000", kind, p.HTTPGet.Port)
				}
			}
		})
	}
}
