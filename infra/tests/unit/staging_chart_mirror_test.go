// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Staging reads its charts from the OCI mirror on the company forge (#302), which needs a
// login. The platform task, which both the rebuild and every deploy run, logs helm in
// before its first helmfile sync, including the one infra/staging/openbao.sh runs.
func TestStagingPlatformLogsHelmInToTheChartMirrorBeforeAnySync(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles/staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	login := strings.Index(text, "bash infra/staging/chart-mirror.sh login")
	if login < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/chart-mirror.sh login")
	}
	for _, first := range []string{"infra/staging/retry.sh helmfile", "infra/staging/openbao.sh"} {
		i := strings.Index(text, first)
		if i < 0 {
			t.Fatalf("taskfiles/staging.yml no longer runs %s: the pattern is stale", first)
		}
		if login > i {
			t.Errorf("chart-mirror.sh login runs after the first %s", first)
		}
	}
}
