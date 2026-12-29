// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// On staging the screen pass runs on the Docker of the zone host (run_screens_on_zone_host in
// infra/validate/validate.sh), which cannot bind this host's files. These tests run staging's
// validate.sh with a docker that records what it is asked.

// zoneDocker stands in for a remote Docker: it records each call with its DOCKER_HOST, writes a
// report when one is copied out, and exits START_EXIT on start.
const zoneDocker = `echo "${DOCKER_HOST:-local} $*" >>"$RECORD/docker-calls"
case "$1" in
  cp) dest=${!#}
      [[ "$dest" != *:* ]] || exit 0
      [[ -z "${NO_REPORT:-}" ]] || exit 1
      echo '{}' >"$dest" ;;
  start) exit "${START_EXIT:-0}" ;;
  ps) [[ -z "${STALE:-}" ]] || echo "$STALE" ;;
esac
exit 0
`

func zoneHostRun(t *testing.T, extraEnv ...string) (validateRun, string) {
	t.Helper()
	double := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(double, []byte("#!/usr/bin/env bash\n"+zoneDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	hosts := filepath.Join(t.TempDir(), "zone-docker-hosts.json")
	if err := os.WriteFile(hosts, []byte(`{"zones":{"us-east-1c":{"docker_host":"ssh://zone@10.78.0.2"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	pressure := filepath.Join(t.TempDir(), "pressure")
	if err := os.MkdirAll(pressure, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"memory", "io"} {
		line := "some avg10=0.00 avg60=0.00 avg300=0.10 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n"
		if err := os.WriteFile(filepath.Join(pressure, name), []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := append([]string{"DEPLOY_GITHUB_API=" + h.server.URL, "DEPLOY_STATUS_TOKEN_FILE=" + token,
		"VALIDATE_SCREENS_CMD=run_screens", "DOCKER_DOUBLE=" + double, "VALIDATE_PRESSURE_DIR=" + pressure,
		"VALIDATE_SCREENS_DOCKER_HOSTS_FILE=" + hosts, "VALIDATE_CHECKOUT=" + seedCheckout(t)}, extraEnv...)
	run := runValidate(t, "infra/staging/validate.sh", []string{validatedSHA}, env...)
	return run, readOrEmpty(filepath.Join(run.dir, "docker-calls"))
}

func TestStagingRunsTheScreenPassOnTheZoneHost(t *testing.T) {
	run, calls := zoneHostRun(t)
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if calls == "" {
		t.Fatalf("no docker call:\n%s\n%s", run.out, run.stagingLog)
	}
	lines := strings.Split(strings.TrimSpace(calls), "\n")
	var verbs []string
	for _, line := range lines {
		if !strings.HasPrefix(line, "ssh://zone@10.78.0.2 ") {
			t.Errorf("a docker call did not go to the zone host: %q", line)
		}
		if strings.Contains(line, " -v ") {
			t.Errorf("a call binds a file of this host on another host's Docker: %q", line)
		}
		verbs = append(verbs, strings.Fields(line)[1])
	}
	if got, want := strings.Join(verbs, " "), "ps create cp cp cp start cp rm"; got != want {
		t.Errorf("the docker calls were %q, want %q", got, want)
	}
	for _, want := range []string{":/screens", ":/probe", ":/session", "-e SCREENS_RUN=", "--label loop-runtime.screens=1"} {
		if !strings.Contains(calls, want) {
			t.Errorf("no call carries %q:\n%s", want, calls)
		}
	}
	if _, err := os.Stat(filepath.Join(run.dir, "state", "screens", "report.json")); err != nil {
		t.Errorf("the pass's report was not copied back: %v", err)
	}
	if screensStatus(run) != "success" {
		t.Errorf("staging/screens is %q, want success", screensStatus(run))
	}
}

// A failed pass still removes its container, which holds the session, and fails the pass; a
// pass that leaves no report fails too.
func TestTheZoneHostContainerIsRemovedWhenThePassFails(t *testing.T) {
	for name, env := range map[string]string{"the pass fails": "START_EXIT=1", "no report": "NO_REPORT=yes"} {
		t.Run(name, func(t *testing.T) {
			run, calls := zoneHostRun(t, env)
			if !strings.Contains(calls, " rm -f screens-") {
				t.Errorf("the container was not removed:\n%s", calls)
			}
			if screensStatus(run) != "failure" {
				t.Errorf("staging/screens is %q, want failure", screensStatus(run))
			}
		})
	}
}

// A zone host with no Docker recorded fails the pass, and the pass never runs here instead.
func TestAZoneHostWithNoDockerFailsThePass(t *testing.T) {
	run, calls := zoneHostRun(t, "VALIDATE_SCREENS_DOCKER_ZONE=us-east-1b")
	if calls != "" {
		t.Errorf("docker ran without a zone host:\n%s", calls)
	}
	if screensStatus(run) != "failure" {
		t.Errorf("staging/screens is %q, want failure", screensStatus(run))
	}
	if !strings.Contains(run.stagingLog, "no Docker host is recorded for zone us-east-1b") {
		t.Errorf("the log does not say why the pass did not run:\n%s", run.stagingLog)
	}
}

// A pass killed by SIGKILL runs no trap and leaves its container, with the session, on the zone
// host: the next pass removes it before it creates its own.
func TestTheNextPassRemovesTheContainerAKilledPassLeft(t *testing.T) {
	run, calls := zoneHostRun(t, "STALE=c0ffee1 c0ffee2")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	removed := strings.Index(calls, " rm -f c0ffee1 c0ffee2")
	created := strings.Index(calls, " create ")
	if removed < 0 || created < 0 || removed > created {
		t.Errorf("the containers a killed pass left were not removed before the create:\n%s", calls)
	}
	if !strings.Contains(run.stagingLog, "removed 2 container(s) an earlier screen pass left") {
		t.Errorf("the log does not count the containers removed:\n%s", run.stagingLog)
	}
}
