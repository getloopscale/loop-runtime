// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// promtailMarker is Promtail's regex for a marker line (infra/helm/promtail/values.yaml.gotmpl):
// only lines it matches carry loop_runtime_phase, and only those are in a build's default log.
var promtailMarker = regexp.MustCompile(`^::loop-runtime:: phase=(\S+) step=(\S+) level=(\S+)`)

// runBuildImageStep runs the image step's container command with fake buildkitd and
// buildctl: buildctl answers the daemon check, then prints buildOutput and exits buildExit.
func runBuildImageStep(t *testing.T, buildOutput string, buildExit int) (string, int) {
	t.Helper()
	wf, err := NewWorkflowBuilder(testInfraParams()).Build(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	c := findContainer(t, wf, "build-image-api")
	bin := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("buildkitd", "exec sleep 30\n")
	write("buildctl", `case "$*" in *"debug workers"*) exit 0 ;; esac
printf '%s\n' "$FAKE_BUILD_OUTPUT" >&2
exit "$FAKE_BUILD_EXIT"
`)
	// The container runs `rootlesskit sh -c <entrypoint> -- buildctl <args>`.
	args := append([]string{"-c", c.Command[3], "--"}, c.Args...)
	cmd := exec.Command("sh", args...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_BUILD_OUTPUT="+buildOutput, "FAKE_BUILD_EXIT="+strconv.Itoa(buildExit))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	default:
		t.Fatal(err)
		return "", -1
	}
}

// The image step failed on staging with a push refused by the registry, and the build's log,
// which shows marker lines alone, had nothing but "Build failed at step build-image-app"
// (#1020). The step now writes its failure and its last output as error markers, like the
// steps the marker wrapper runs.
func TestAFailedImageStepPutsItsErrorInTheBuildLog(t *testing.T) {
	const pushError = `error: failed to solve: failed to push 172.29.0.1:9597/loop-runtime-tenants/tn-1/app:abc: unexpected status from PUT request: 413 Request Entity Too Large`

	out, exit := runBuildImageStep(t, pushError, 1)

	if exit != 1 {
		t.Errorf("the step exited %d, want buildctl's 1\n%s", exit, out)
	}
	var errorLines []string
	for _, line := range regexp.MustCompile(`\r?\n`).Split(out, -1) {
		if m := promtailMarker.FindStringSubmatch(line); m != nil && m[2] == "build-image-api" && m[3] == "error" {
			errorLines = append(errorLines, line)
		}
	}
	found := false
	for _, line := range errorLines {
		if regexp.MustCompile(`413 Request Entity Too Large`).MatchString(line) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no error marker of step build-image-api carries the push error; markers %q\noutput:\n%s", errorLines, out)
	}
}

// A build that succeeds still exits 0, with a start and a completion marker.
func TestASucceededImageStepMarksItsStartAndEnd(t *testing.T) {
	out, exit := runBuildImageStep(t, "#12 DONE 0.1s", 0)

	if exit != 0 {
		t.Fatalf("the step exited %d\n%s", exit, out)
	}
	var levels []string
	for _, line := range regexp.MustCompile(`\r?\n`).Split(out, -1) {
		if m := promtailMarker.FindStringSubmatch(line); m != nil && m[2] == "build-image-api" {
			levels = append(levels, m[3])
		}
	}
	if len(levels) != 2 || levels[0] != "info" || levels[1] != "info" {
		t.Fatalf("markers of the step %v, want a start and a completion\n%s", levels, out)
	}
}
