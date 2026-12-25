// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A clone that stops receiving data fails within minutes, with the step that stalled named,
// instead of holding its job until the job's timeout (#1603). Every checkout of ci.yml has a
// timeout of its own, shorter than its job's, and sets git's low speed limit
// (GIT_HTTP_LOW_SPEED_LIMIT and GIT_HTTP_LOW_SPEED_TIME, the environment form of
// http.lowSpeedLimit and http.lowSpeedTime), so a stalled transfer aborts and checkout's own
// retry gets a fresh connection.
func TestEveryCheckoutOfCIFailsFastWhenTheCloneStalls(t *testing.T) {
	var wf struct {
		Jobs map[string]struct {
			TimeoutMinutes int `yaml:"timeout-minutes"`
			Steps          []struct {
				Name           string            `yaml:"name"`
				Uses           string            `yaml:"uses"`
				TimeoutMinutes int               `yaml:"timeout-minutes"`
				Env            map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "ci.yml")), &wf); err != nil {
		t.Fatal(err)
	}
	positive := func(v string) (int, bool) {
		n, err := strconv.Atoi(v)
		return n, err == nil && n > 0
	}
	checkouts := 0
	for name, job := range wf.Jobs {
		for i, step := range job.Steps {
			if !strings.HasPrefix(step.Uses, "actions/checkout@") {
				continue
			}
			checkouts++
			where := name + " step " + strconv.Itoa(i)
			if step.TimeoutMinutes < 1 || step.TimeoutMinutes > 5 {
				t.Errorf("%s: the checkout has timeout-minutes %d, want 1 to 5", where, step.TimeoutMinutes)
			}
			if job.TimeoutMinutes > 0 && step.TimeoutMinutes >= job.TimeoutMinutes {
				t.Errorf("%s: the checkout's timeout of %d minutes is not shorter than its job's %d", where, step.TimeoutMinutes, job.TimeoutMinutes)
			}
			if _, ok := positive(step.Env["GIT_HTTP_LOW_SPEED_LIMIT"]); !ok {
				t.Errorf("%s: the checkout sets no positive GIT_HTTP_LOW_SPEED_LIMIT (%q)", where, step.Env["GIT_HTTP_LOW_SPEED_LIMIT"])
			}
			seconds, ok := positive(step.Env["GIT_HTTP_LOW_SPEED_TIME"])
			if !ok {
				t.Errorf("%s: the checkout sets no positive GIT_HTTP_LOW_SPEED_TIME (%q)", where, step.Env["GIT_HTTP_LOW_SPEED_TIME"])
			} else if seconds >= step.TimeoutMinutes*60 {
				t.Errorf("%s: GIT_HTTP_LOW_SPEED_TIME %d s does not end a stall before the step's %d minutes", where, seconds, step.TimeoutMinutes)
			}
		}
	}
	if checkouts == 0 {
		t.Fatal("ci.yml has no checkout step: this test checked nothing")
	}
}
