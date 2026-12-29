// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The scripts these tests run read the GitHub run they are in: ci_prior_verdict.py returns
// "run everything" on GITHUB_EVENT_NAME=workflow_dispatch, others read GITHUB_SHA or write
// to GITHUB_OUTPUT. The tests pass os.Environ() to them, so a dispatched CI run failed
// TestPriorVerdictReusesWhatAGreenFullTierRunAtTheSameInputsVerified and
// TestPriorVerdictTriesTheCandidatesInOrder while every pull request passed: the verdict
// came from the runner, not from the fixture. TestMain drops the run's context before any
// test starts, so a test sees what it would see on a laptop. GITHUB_TOKEN stays: a test
// that reads GitHub asks for it by name.

package unit

import (
	"os"
	"strings"
	"testing"
)

// runnerContextKept is the one GITHUB_ variable a test may read from its environment.
const runnerContextKept = "GITHUB_TOKEN"

func TestMain(m *testing.M) {
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GITHUB_") && name != runnerContextKept {
			os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}

func TestTheGitHubRunContextDoesNotReachTheTests(t *testing.T) {
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GITHUB_") && name != runnerContextKept {
			t.Errorf("%s reaches the tests from the runner; a script they run would read it instead of its fixture", name)
		}
	}
}
