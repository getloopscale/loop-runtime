// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The cache and clone steps run `sh -c` in loop-runtime-clone-runner, an Alpine image, so
// `sh` is BusyBox ash. The image they used before was RHEL-based, where `sh` is
// bash, and a bash-only construct worked there and fails here with
// "syntax error: unexpected redirection" — measured on cache-save when the image
// changed (#394). Cache save is best-effort, so the failure would not even stop the
// build: the cache would silently never be written.
var bashOnlyConstruct = regexp.MustCompile(`<<<|\bread\s+-[a-zA-Z]*a|\[@\]|\[\[\s|\bdeclare\s+-a\b`)

func TestShellStepsInTheCloneRunnerUseOnlyPosixSh(t *testing.T) {
	rendered := renderChart(t, publishedChart(t, "loop-runtime-build-cwts"), "posix-sh", nil)
	var checked int
	for _, doc := range strings.Split(rendered, "\n---") {
		var cwt struct {
			Kind     string                `yaml:"kind"`
			Metadata struct{ Name string } `yaml:"metadata"`
			Spec     struct {
				Templates []struct {
					Name      string `yaml:"name"`
					Container *struct {
						Image   string   `yaml:"image"`
						Command []string `yaml:"command"`
					} `yaml:"container"`
				} `yaml:"templates"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &cwt); err != nil || cwt.Kind != "ClusterWorkflowTemplate" {
			continue
		}
		for _, tpl := range cwt.Spec.Templates {
			c := tpl.Container
			if c == nil || !strings.Contains(c.Image, "loop-runtime-clone-runner") || len(c.Command) < 3 || c.Command[0] != "sh" {
				continue
			}
			checked++
			for i, line := range strings.Split(c.Command[2], "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "#") {
					continue
				}
				if bashOnlyConstruct.MatchString(line) {
					t.Errorf("%s/%s line %d uses a bash-only construct under BusyBox sh: %s",
						cwt.Metadata.Name, tpl.Name, i+1, strings.TrimSpace(line))
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no `sh -c` step running loop-runtime-clone-runner was found; the check measured nothing")
	}
}
