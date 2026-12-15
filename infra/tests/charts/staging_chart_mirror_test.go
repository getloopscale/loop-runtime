// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The staging rebuild used to add every third-party chart repository the helmfiles name,
// and one GitHub Pages address that stopped answering from the host failed whole rebuilds
// (#302). In staging every repository is the OCI mirror on GHCR (#475), which
// infra/staging/chart-mirror.sh fills from the upstream repositories. The other
// environments keep the upstream ones.

const stagingChartMirror = "ghcr.io/getloopscale/charts"

// helmfileBuildEnv is what the helmfiles read with requiredEnv; build only renders them.
var helmfileBuildEnv = []string{
	"LOOP_RUNTIME_DB_PASSWORD=unused",
	"LOOP_RUNTIME_CELL_CONTEXT=cell-0",
	"LOOP_RUNTIME_CORE_API_ALB_DNS_NAME=core.example",
	"LOOP_RUNTIME_LOKI_ALB_DNS_NAME=loki.example",
	"OPENBAO_AWS_KMS_KEY_ID=unused",
}

type builtRepository struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
	OCI  bool   `yaml:"oci"`
}

func builtRepositories(t *testing.T, helmfile, env string, extra ...string) []builtRepository {
	t.Helper()
	return builtRepositoriesWith(t, helmfileBuildEnv, helmfile, env, extra...)
}

// builtRepositoriesWith is builtRepositories for an environment that reads more than
// helmfileBuildEnv holds.
func builtRepositoriesWith(t *testing.T, extraEnv []string, helmfile, env string, extra ...string) []builtRepository {
	t.Helper()
	// A selector that matches no release: build then renders the repositories without
	// pulling a chart, and an OCI repository would be pulled from the network.
	args := append([]string{"-f", "infra/helmfile/" + helmfile, "-e", env, "--selector", "name=no-release-has-this-name"}, extra...)
	out, stderr, err := helmfileRunResult(t, extraEnv, append(args, "build")...)
	if err != nil && !strings.Contains(stderr, "no releases found that matches specified selector") {
		t.Fatalf("helmfile build of %s: %v\n%s", helmfile, err, truncate(stderr, 1500))
	}
	var repos []builtRepository
	for _, doc := range strings.Split(out, "\n---\n") {
		var state struct {
			Repositories []builtRepository `yaml:"repositories"`
		}
		if err := yaml.Unmarshal([]byte(doc), &state); err != nil {
			t.Fatalf("decode helmfile build of %s: %v", helmfile, err)
		}
		repos = append(repos, state.Repositories...)
	}
	return repos
}

func repositoryNames(repos []builtRepository) string {
	names := make([]string, 0, len(repos))
	for _, r := range repos {
		names = append(names, r.Name)
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

var stagingHelmfiles = []string{"core.helmfile.yaml.gotmpl", "build.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl", "secrets.helmfile.yaml.gotmpl"}

func TestStagingReadsEveryChartRepositoryFromTheMirror(t *testing.T) {
	for _, h := range stagingHelmfiles {
		repos := builtRepositories(t, h, "staging")
		if len(repos) == 0 {
			t.Errorf("%s: staging declares no repository", h)
		}
		for _, r := range repos {
			if r.URL != stagingChartMirror || !r.OCI {
				t.Errorf("%s: repository %s = %s (oci %v), want oci %s", h, r.Name, r.URL, r.OCI, stagingChartMirror)
			}
		}
	}
}

// The mirror branch lists the repository names again; they must be the names of the
// upstream branch, or a chart reference would point at a repository that does not exist.
func TestTheMirrorNamesTheSameRepositoriesAsUpstream(t *testing.T) {
	for _, h := range stagingHelmfiles {
		mirrored := repositoryNames(builtRepositories(t, h, "staging"))
		upstream := builtRepositories(t, h, "staging", "--state-values-set", "chartMirror=")
		for _, r := range upstream {
			if r.URL == stagingChartMirror {
				t.Errorf("%s: chartMirror= still reads %s from the mirror", h, r.Name)
			}
		}
		if got := repositoryNames(upstream); got != mirrored {
			t.Errorf("%s: mirror names %q, upstream names %q", h, mirrored, got)
		}
	}
}

func TestProductionKeepsTheUpstreamChartRepositories(t *testing.T) {
	for _, h := range []string{"core.helmfile.yaml.gotmpl", "secrets.helmfile.yaml.gotmpl"} {
		for _, r := range builtRepositories(t, h, "prod") {
			if r.URL == stagingChartMirror {
				t.Errorf("%s prod: repository %s reads the staging mirror", h, r.Name)
			}
		}
	}
}
