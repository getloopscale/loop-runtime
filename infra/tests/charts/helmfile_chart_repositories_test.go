// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// Every release that names its chart as <repository>/<chart> must find that repository in the
// same rendered state, mirror or not. On 2026-12-18 the preprod cell-0 sync failed with "repo
// loopsandbox not found": the chart mirror branch of cell.helmfile.yaml.gotmpl did not declare
// the loopsandbox repository, and staging, the only other mirrored environment, runs no
// sandbox release, so nothing had rendered that pair before.
func TestEveryReleaseFindsTheRepositoryOfItsChart(t *testing.T) {
	envs := []struct {
		name  string
		extra []string
	}{
		{"staging", helmfileBuildEnv},
		{"preprod", append(append([]string{}, helmfileBuildEnv...), preprodOutputs...)},
	}
	for _, h := range stagingHelmfiles {
		for _, e := range envs {
			declared := map[string]bool{}
			for _, r := range builtRepositoriesWith(t, e.extra, h, e.name) {
				declared[r.Name] = true
			}
			// The release names come from the upstream render in preprod (see builtReleases);
			// the repositories above are the mirror's.
			for _, r := range builtReleases(t, e.extra, h, e.name) {
				if strings.HasPrefix(r.Chart, ".") || strings.HasPrefix(r.Chart, "/") || strings.Contains(r.Chart, "://") {
					continue // a local chart or an explicit URL needs no repository
				}
				repo, _, found := strings.Cut(r.Chart, "/")
				if !found {
					t.Errorf("%s %s: release %s names chart %q without a repository", h, e.name, r.Name, r.Chart)
					continue
				}
				if !declared[repo] {
					t.Errorf("%s %s: release %s reads chart %s, and the state declares no repository %s", h, e.name, r.Name, r.Chart, repo)
				}
			}
		}
	}
}
