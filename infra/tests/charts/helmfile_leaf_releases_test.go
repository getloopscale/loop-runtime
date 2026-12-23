// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type builtRelease struct {
	Name            string   `yaml:"name"`
	Namespace       string   `yaml:"namespace"`
	Needs           []string `yaml:"needs"`
	ContinueOnError *bool    `yaml:"continueOnError"`
	Installed       *bool    `yaml:"installed"`
	Chart           string   `yaml:"chart"`
}

// builtReleases renders a helmfile's releases with `helmfile build`. Build pulls the OCI
// charts; preprod's are in its ECR mirror, which CI cannot read, so preprod renders with the
// upstream repositories and our copies of the OCI charts (upstreamCharts). The releases are
// the same either way.
func builtReleases(t *testing.T, extraEnv []string, helmfile, env string) []builtRelease {
	t.Helper()
	args := []string{"-f", "infra/helmfile/" + helmfile, "-e", env}
	if env == "preprod" {
		args = append(args, upstreamCharts...)
	}
	out, stderr, err := helmfileRunResult(t, extraEnv, append(args, "build")...)
	if err != nil {
		t.Fatalf("helmfile build of %s for %s: %v\n%s", helmfile, env, err, truncate(stderr, 1500))
	}
	var releases []builtRelease
	for _, doc := range strings.Split(out, "\n---\n") {
		var state struct {
			Releases []builtRelease `yaml:"releases"`
		}
		if err := yaml.Unmarshal([]byte(doc), &state); err != nil {
			t.Fatalf("decode helmfile build of %s: %v", helmfile, err)
		}
		releases = append(releases, state.Releases...)
	}
	return releases
}

// needed reports whether a needs entry ([context/][namespace/]name) names the release.
func needed(entry string, r builtRelease) bool {
	parts := strings.Split(entry, "/")
	if parts[len(parts)-1] != r.Name {
		return false
	}
	return len(parts) == 1 || parts[len(parts)-2] == r.Namespace
}

// A leaf release, one no other release needs in any environment, keeps the round going when it
// fails: helmfile still syncs every independent release and reports every failure at once, and
// the sync still exits non-zero (#659). A release another release needs, in staging or preprod,
// keeps failing fast, since its dependents would only be skipped.
func TestEveryLeafReleaseContinuesOnError(t *testing.T) {
	envs := []struct {
		name  string
		extra []string
	}{
		{"staging", helmfileBuildEnv},
		{"preprod", append(append([]string{}, helmfileBuildEnv...), preprodOutputs...)},
	}
	for _, h := range []string{"core.helmfile.yaml.gotmpl", "build.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl", "secrets.helmfile.yaml.gotmpl"} {
		perEnv := map[string][]builtRelease{}
		var all []builtRelease
		for _, e := range envs {
			releases := builtReleases(t, e.extra, h, e.name)
			if len(releases) == 0 {
				t.Fatalf("%s %s: no releases", h, e.name)
			}
			perEnv[e.name] = releases
			all = append(all, releases...)
		}
		isNeeded := func(r builtRelease) bool {
			for _, other := range all {
				for _, entry := range other.Needs {
					if needed(entry, r) {
						return true
					}
				}
			}
			return false
		}
		for _, e := range envs {
			for _, r := range perEnv[e.name] {
				continues := r.ContinueOnError != nil && *r.ContinueOnError
				switch {
				case !isNeeded(r) && !continues:
					t.Errorf("%s %s: %s/%s is a leaf release and does not set continueOnError: true", h, e.name, r.Namespace, r.Name)
				case isNeeded(r) && continues:
					t.Errorf("%s %s: %s/%s is needed by another release and must fail fast, not set continueOnError", h, e.name, r.Namespace, r.Name)
				}
			}
		}
	}
}
