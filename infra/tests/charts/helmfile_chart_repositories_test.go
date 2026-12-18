// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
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
			// list names each release's chart and, unlike build, pulls none.
			out, stderr, err := helmfileListResult(t, e.extra, "-f", "infra/helmfile/"+h, "-e", e.name, "list", "--output", "json")
			if err != nil {
				t.Fatalf("helmfile list of %s for %s: %v\n%s", h, e.name, err, truncate(stderr, 1500))
			}
			var releases []struct {
				Name  string `json:"name"`
				Chart string `json:"chart"`
			}
			if err := json.Unmarshal([]byte(out), &releases); err != nil {
				t.Fatalf("decode helmfile list of %s for %s: %v", h, e.name, err)
			}
			if len(releases) == 0 {
				t.Fatalf("%s %s: no releases", h, e.name)
			}
			var charts []struct{ release, chart string }
			for _, r := range releases {
				charts = append(charts, struct{ release, chart string }{r.Name, r.Chart})
			}
			for _, c := range charts {
				if strings.HasPrefix(c.chart, ".") || strings.HasPrefix(c.chart, "/") || strings.Contains(c.chart, "://") {
					continue // a local chart or an explicit URL needs no repository
				}
				repo, _, found := strings.Cut(c.chart, "/")
				if !found {
					t.Errorf("%s %s: release %s names chart %q without a repository", h, e.name, c.release, c.chart)
					continue
				}
				if !declared[repo] {
					t.Errorf("%s %s: release %s reads chart %s, and the state declares no repository %s", h, e.name, c.release, c.chart, repo)
				}
			}
		}
	}
}

// helmfileListResult runs helmfile without the --skip-deps helmfileRunResult adds, which list
// does not take.
func helmfileListResult(t *testing.T, extraEnv []string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command("helmfile", args...)
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), extraEnv...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	out, err := cmd.Output()
	return string(out), errBuf.String(), err
}
