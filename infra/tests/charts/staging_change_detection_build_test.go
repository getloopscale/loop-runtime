// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// infra/staging/sync-changed.sh decides which releases a deploy syncs from
// `helmfile build --embed-values`, and syncs every selected release when that build fails.
// Unlike `sync`, the build reads the values files of releases that are not installed, so the
// data-plane releases staging leaves out (loop-runtime-memory, -rag and -lens, with no values
// file for staging) failed the build of core, and every deploy synced the releases of core in
// full: 51 releases and 2 min 9 s of the 12 min deploy of 915a7b197. This test runs the build each
// helmfile of the deploy gets.

package charts

import (
	"slices"
	"testing"
)

func TestEveryStagingHelmfileBuildsWithItsValuesEmbedded(t *testing.T) {
	for _, helmfile := range []string{
		"core.helmfile.yaml.gotmpl",
		"build.helmfile.yaml.gotmpl",
		"cell.helmfile.yaml.gotmpl",
		"secrets.helmfile.yaml.gotmpl",
	} {
		t.Run(helmfile, func(t *testing.T) {
			t.Parallel()
			env := slices.Concat(helmfileBuildEnv, uniqueEnvOutputs("staging"), managedDatabaseEnv)
			if stderr, err := helmfileBuildEmbedded(t, env, "-f", "infra/helmfile/"+helmfile, "-e", "staging"); err != nil {
				t.Fatalf("helmfile build --embed-values of %s for staging failed, so sync-changed.sh syncs all of it: %v\n%s",
					helmfile, err, truncate(stderr, 1500))
			}
		})
	}
}
