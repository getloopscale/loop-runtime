// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// The workflow controller requeues a workflow DEFAULT_REQUEUE_TIME after each update, 10s
// unless set. Every step of a build started on a multiple of 10 s on staging (2026-12-29,
// 20 builds of 170 to 213 s), so a build of nine steps in sequence waited about a minute
// between them. The controller is told to requeue after one second.
func TestTheWorkflowControllerRequeuesAfterOneSecond(t *testing.T) {
	data, path, err := helmValues("argo-workflows")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Controller struct {
			ExtraEnv []struct {
				Name  string `yaml:"name"`
				Value string `yaml:"value"`
			} `yaml:"extraEnv"`
		} `yaml:"controller"`
	}
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	for _, env := range values.Controller.ExtraEnv {
		if env.Name == "DEFAULT_REQUEUE_TIME" {
			if env.Value != "1s" {
				t.Errorf("%s sets DEFAULT_REQUEUE_TIME to %q, want 1s", path, env.Value)
			}
			return
		}
	}
	t.Errorf("%s does not set DEFAULT_REQUEUE_TIME in controller.extraEnv; the controller requeues after 10s", path)
}
