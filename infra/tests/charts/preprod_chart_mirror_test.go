// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// Pre-prod reads every third-party chart from an OCI mirror in the account's own ECR (#644): a
// slow answer from github.com failed whole install rounds there. The mirror is derived from the
// account and region the environment already names, so another account gets its own mirror.
func TestPreprodReadsEveryChartRepositoryFromItsECRMirror(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", "environments", "preprod.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		ChartMirror string `yaml:"chartMirror"`
		AWS         struct {
			AccountID string `yaml:"accountId"`
			Region    string `yaml:"region"`
		} `yaml:"aws"`
	}
	if err := yaml.Unmarshal(data, &env); err != nil {
		t.Fatal(err)
	}
	want := env.AWS.AccountID + ".dkr.ecr." + env.AWS.Region + ".amazonaws.com/loopscale-charts"
	if env.ChartMirror != want {
		t.Fatalf("preprod chartMirror = %q, want %q", env.ChartMirror, want)
	}
	extra := append(append([]string{}, helmfileBuildEnv...), preprodOutputs...)
	for _, h := range []string{"core.helmfile.yaml.gotmpl", "build.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl", "secrets.helmfile.yaml.gotmpl"} {
		for _, r := range builtRepositoriesWith(t, extra, h, "preprod") {
			if r.URL != want || !r.OCI {
				t.Errorf("%s preprod: repository %s reads %s (oci %v), want the mirror %s", h, r.Name, r.URL, r.OCI, want)
			}
		}
	}
}
