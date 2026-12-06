// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// The policy-controller webhook admits pods with failurePolicy Fail. Once tenant namespaces
// opt in to image verification (#56), a single webhook pod would be a hard dependency of
// every tenant pod, and the chart's PodDisruptionBudget (minAvailable 1) would block the
// drain of its node. Two replicas keep admission up through a restart or a drain.
func TestPolicyControllerWebhookSurvivesTheLossOfOnePod(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra/helm/policy-controller/values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Webhook struct {
			ReplicaCount        int `yaml:"replicaCount"`
			PodDisruptionBudget struct {
				Enabled      bool `yaml:"enabled"`
				MinAvailable int  `yaml:"minAvailable"`
			} `yaml:"podDisruptionBudget"`
		} `yaml:"webhook"`
	}
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	w := values.Webhook
	if w.ReplicaCount < 2 {
		t.Errorf("webhook.replicaCount is %d: one pod down stops every admission", w.ReplicaCount)
	}
	if !w.PodDisruptionBudget.Enabled {
		t.Error("webhook.podDisruptionBudget is not enabled: a drain may evict every replica at once")
	}
	if w.PodDisruptionBudget.MinAvailable < 1 || w.PodDisruptionBudget.MinAvailable >= w.ReplicaCount {
		t.Errorf("webhook.podDisruptionBudget.minAvailable is %d with %d replicas: it must keep one pod and let one go",
			w.PodDisruptionBudget.MinAvailable, w.ReplicaCount)
	}
}
