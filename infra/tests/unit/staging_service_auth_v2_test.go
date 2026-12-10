// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"testing"
)

// Staging refuses v1 signatures and unsigned service-auth (#399). Both signers, loop-console
// and the platform MCP server, sign v2 since loop-console build 0579f4e: on 2026-12-10 the API
// counted no v1 and no unsigned call in the 45 minutes after that build went live.
func TestTheStagingAPIRequiresServiceAuthSignatureV2(t *testing.T) {
	values := readRepoFile(t, "infra", "helmfile", "values", "staging", "loop-runtime-api.yaml.gotmpl")
	if !regexp.MustCompile(`(?m)^\s+loopRuntimeServiceAuthRequireSignatureV2: "true"$`).MatchString(values) {
		t.Error(`the staging API does not set loopRuntimeServiceAuthRequireSignatureV2: "true"`)
	}
}
