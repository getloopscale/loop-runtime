// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Helm keeps every retained revision of a release in its own Secret, values and manifest
// included. Left unset, Helmfile passes no --history-max and Helm keeps 10. Every helmfile
// sets the number itself, so how much configuration history the clusters hold is a
// decision written down, and a value rotated away stops being readable sooner.
func TestEveryHelmfileLimitsTheReleaseHistory(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(repoRoot(t), "infra", "helmfile", "*.helmfile.yaml.gotmpl"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no helmfile under infra/helmfile (err=%v); the test would pass vacuously", err)
	}
	for _, path := range paths {
		helmfile := filepath.Base(path)
		t.Run(strings.TrimSuffix(helmfile, ".helmfile.yaml.gotmpl"), func(t *testing.T) {
			t.Parallel()
			// staging is declared by every helmfile, the secrets one included. A selector
			// that matches no release renders the state without pulling a chart.
			out, stderr, err := helmfileRunResult(t, helmfileBuildEnv,
				"-f", "infra/helmfile/"+helmfile, "-e", "staging",
				"--selector", "name=no-release-has-this-name", "build")
			if err != nil && !strings.Contains(stderr, "no releases found that matches specified selector") {
				t.Fatalf("helmfile build of %s: %v\n%s", helmfile, err, truncate(stderr, 1500))
			}
			docs := 0
			for _, doc := range strings.Split(out, "\n---\n") {
				var state struct {
					HelmDefaults struct {
						HistoryMax *int `yaml:"historyMax"`
					} `yaml:"helmDefaults"`
				}
				if err := yaml.Unmarshal([]byte(doc), &state); err != nil {
					t.Fatalf("decode helmfile build of %s: %v", helmfile, err)
				}
				if strings.TrimSpace(doc) == "" {
					continue
				}
				docs++
				switch got := state.HelmDefaults.HistoryMax; {
				case got == nil:
					t.Errorf("%s: helmDefaults.historyMax is not set, so Helm keeps 10 revisions of every release", helmfile)
				case *got < 1 || *got >= 10:
					t.Errorf("%s: helmDefaults.historyMax = %d, want between 1 and 9 (0 keeps every revision, 10 is Helm's default)", helmfile, *got)
				}
			}
			if docs == 0 {
				t.Fatalf("helmfile build of %s printed no state", helmfile)
			}
		})
	}
}
