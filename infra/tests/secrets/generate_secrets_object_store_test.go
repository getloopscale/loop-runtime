// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package secrets

import (
	"strings"
	"testing"
)

// The platform runs no object store of its own, so an install that names no store keys
// stops at the secret scripts instead of at the first upload.
func TestSecretScriptsRefuseAnInstallWithoutObjectStoreKeys(t *testing.T) {
	cleared := []string{"LOOP_RUNTIME_S3_ACCESS_KEY=", "LOOP_RUNTIME_S3_SECRET_KEY="}
	core := runScript(t, "../../helmfile/scripts/generate-secrets.sh", dbRolesProfile,
		append([]string{secretRecordEnv + "=" + t.TempDir() + "/secrets.tsv"}, cleared...), "standalone", "core")
	if core.code == 0 || !strings.Contains(core.output(), "LOOP_RUNTIME_S3_ACCESS_KEY") {
		t.Errorf("generate-secrets.sh ran without object store keys:\n%s", core)
	}
	build := runScript(t, "../../helmfile/scripts/generate-build-secrets.sh", coldBuildProfile,
		append([]string{"HOME=" + t.TempDir()}, cleared...), "standalone")
	if build.code == 0 || !strings.Contains(build.output(), "LOOP_RUNTIME_S3_ACCESS_KEY") {
		t.Errorf("generate-build-secrets.sh ran without object store keys:\n%s", build)
	}
}
