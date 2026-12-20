// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// Every chart preprod installs from its mirror is pinned by the OCI manifest digest git records
// (#664): the install pulls <chart>@sha256:<digest>, so a package replaced in ECR fails the
// pull, even with IMMUTABLE tags, and the check does not rest on whoever published it.
func TestPreprodPinsEveryMirroredChartByItsDigest(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", "environments", "preprod.charts.lock"))
	if err != nil {
		t.Fatal(err)
	}
	locked := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		// "<chart> <version> <sha256>", and for a chart from an OCI registry its source digest (#696).
		if f := strings.Fields(line); (len(f) == 3 || len(f) == 4) && !strings.HasPrefix(line, "#") {
			locked[f[0]+" "+f[1]] = true
		}
	}
	digest := regexp.MustCompile(`^([^@]+)@sha256:[0-9a-f]{64}$`)
	extra := append(append([]string{}, helmfileBuildEnv...), preprodOutputs...)
	mirrored := map[string]bool{}
	for _, h := range []string{"core.helmfile.yaml.gotmpl", "build.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl", "secrets.helmfile.yaml.gotmpl"} {
		for _, r := range builtRepositoriesWith(t, extra, h, "preprod") {
			mirrored[r.Name] = true
		}
		out, stderr, err := helmfileRunResult(t, extra, "-f", "infra/helmfile/"+h, "-e", "preprod", "list", "--skip-charts", "--output=json")
		if err != nil {
			t.Fatalf("helmfile list of %s: %v\n%s", h, err, truncate(stderr, 1500))
		}
		var releases []struct {
			Name    string `json:"name"`
			Chart   string `json:"chart"`
			Version string `json:"version"`
		}
		if err := json.Unmarshal([]byte(out), &releases); err != nil {
			t.Fatalf("decode helmfile list of %s: %v\n%s", h, err, out)
		}
		for _, r := range releases {
			repo, chart, ok := strings.Cut(r.Chart, "/")
			if !ok || !mirrored[repo] {
				continue
			}
			m := digest.FindStringSubmatch(r.Version)
			if m == nil {
				t.Errorf("%s preprod: release %s installs %s %q, which no digest pins", h, r.Name, r.Chart, r.Version)
				continue
			}
			if !locked[chart+" "+m[1]] {
				t.Errorf("%s preprod: release %s pins %s %s, which preprod.charts.lock does not record", h, r.Name, chart, m[1])
			}
		}
	}
}
