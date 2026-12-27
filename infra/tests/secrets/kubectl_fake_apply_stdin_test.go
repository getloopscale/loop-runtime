// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package secrets

import "testing"

// generate-secrets.sh and generate-build-secrets.sh pipe their manifests into
// `kubectl apply -f -` under `set -o pipefail`. The real kubectl reads the whole
// manifest before it answers. A fake that returns without reading lets the writer
// die of SIGPIPE when it has not finished writing, and the script exits 141 for a
// reason no cluster produces: TestGenerateSecretsBootstrapSecretIsNotFixed failed
// that way in a run of the whole suite. The manifest here is larger than a pipe
// holds, so a fake that does not read fails every time, not only when the
// scheduler lets the fake exit first.
func TestTheGenerateSecretsKubectlFakesReadTheManifestTheyApply(t *testing.T) {
	script := writeFixture(t, t.TempDir(), "apply.sh", `set -euo pipefail
head -c 1048576 /dev/zero | kubectl apply -f - >/dev/null
echo applied
`)
	for _, profile := range []string{dbRolesProfile, coldBuildProfile} {
		t.Run(profile, func(t *testing.T) {
			run := runScript(t, script, profile, nil)
			expectExit(t, run, 0, "applied")
		})
	}
}
