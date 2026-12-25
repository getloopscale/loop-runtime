// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"testing"
)

// A restore from the backups assumes that a commit is confirmed once a synchronous quorum
// holds it, and that only a total loss sends the platform to its archive (#1309, #1550). The
// environments where that design is proven run the quorum: three instances, and a commit
// that waits for one standby and is refused when none answers.
var quorumEnvironments = map[string][]string{
	"staging": stagingOutputs,
	"preprod": preprodOutputs,
}

func TestPlatformPostgresRunsASynchronousQuorum(t *testing.T) {
	for env, outputs := range quorumEnvironments {
		t.Run(env, func(t *testing.T) {
			rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "platform-postgres", "infra/helm/platform-postgres", outputs...)
			cluster := renderedObject(t, rendered, "Cluster", "platform-postgres")
			if cluster == nil {
				t.Fatal("no Cluster platform-postgres")
			}
			if got := dig(cluster, "spec", "instances"); got != 3 {
				t.Errorf("instances = %v, want 3: a primary and two standbys, so one standby's loss still leaves a quorum", got)
			}
			sync, _ := dig(cluster, "spec", "postgresql", "synchronous").(map[string]any)
			if n, _ := sync["number"].(int); n < 1 {
				t.Errorf("synchronous = %v, want at least one standby to hold each commit", sync)
			}
			if got := sync["dataDurability"]; got != "required" {
				t.Errorf("synchronous.dataDurability = %v, want required: a commit no standby holds is not confirmed", got)
			}
			if got := sync["failoverQuorum"]; got != true {
				t.Errorf("synchronous.failoverQuorum = %v, want true: a standby that may lack an acknowledged commit must not be promoted", got)
			}
		})
	}
}
