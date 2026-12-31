// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Once an official round is red, infra/staging/failed-spec-rerun.sh runs the journeys of its failed
// specs again, alone, on the same commit, to tell a failure that reproduces from a suspected flake
// within minutes. It is diagnosis only: it never posts staging/validate or staging/validate-full,
// its own staging/failed-spec-rerun is never success, and a suspected flake becomes an issue
// (alarm.sh) instead of a green.

const rerunSHA = "89abcdef0123456789abcdef0123456789abcdef"

type rerunRun struct {
	out      string
	err      error
	statuses []map[string]string
	devLoop  string
	alarms   string
}

// runFailedSpecRerun runs the script over a validate log with the given lines, with dev-loop.sh
// standing in as a script that prints devLoopOut and exits devLoopExit.
func runFailedSpecRerun(t *testing.T, logLines string, devLoopOut string, devLoopExit int) rerunRun {
	t.Helper()
	state, stubs, record := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "logs", rerunSHA+".validate.log"), []byte(logLines), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"curl": fmt.Sprintf(`#!/usr/bin/env bash
url="" data=""
while (( $# )); do case "$1" in -d) data=$2; shift ;; http*) url=$1 ;; esac; shift; done
[[ "$url" != */statuses/* ]] || echo "$data" >>%q/statuses
`, record),
		"github-token": "#!/bin/sh\necho t\n",
		"alarm":        fmt.Sprintf("#!/usr/bin/env bash\necho \"$1 $2 | $3\" >>%q/alarms\n", record),
		"dev-loop": fmt.Sprintf("#!/usr/bin/env bash\necho \"$* bind=${DEV_LOOP_BIND_FIXTURE:-}\" >>%q/dev-loop\nprintf '%%s\\n' %q\nexit %d\n",
			record, devLoopOut, devLoopExit),
	} {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "failed-spec-rerun.sh"), rerunSHA)
	cmd.Env = append(os.Environ(),
		"PATH="+stubs+":"+os.Getenv("PATH"),
		"RERUN_DEPLOY_STATE="+state,
		"RERUN_DEV_LOOP="+filepath.Join(stubs, "dev-loop"),
		"RERUN_ALARM="+filepath.Join(stubs, "alarm"),
		"RERUN_GITHUB_API=https://github.test",
		"RERUN_GITHUB_TOKEN_CMD="+filepath.Join(stubs, "github-token"),
	)
	out, err := cmd.CombinedOutput()
	r := rerunRun{out: string(out), err: err, devLoop: strings.TrimSpace(readOrEmpty(filepath.Join(record, "dev-loop"))),
		alarms: readOrEmpty(filepath.Join(record, "alarms"))}
	for _, line := range strings.Split(strings.TrimSpace(readOrEmpty(filepath.Join(record, "statuses"))), "\n") {
		if line == "" {
			continue
		}
		s := map[string]string{}
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			t.Fatalf("a posted status is not JSON: %q", line)
		}
		if s["context"] != "staging/failed-spec-rerun" {
			t.Errorf("the rerun posted %q: it only ever posts staging/failed-spec-rerun", s["context"])
		}
		if s["state"] == "success" {
			t.Errorf("the rerun posted success, which would read as a green: %v", s)
		}
		if len(s["description"]) > 140 {
			t.Errorf("a status is longer than GitHub takes: %q", s["description"])
		}
		r.statuses = append(r.statuses, s)
	}
	return r
}

const redRoundLog = `  [FAIL] App lifecycle [It] step 4: returns a line the app logged on the runtime log stream [live, dogfood, app-lifecycle]
  [FAIL] App lifecycle [It] step 5: answers the ready replicas [live, dogfood, app-lifecycle]
  [FAIL] CLI [It] step 7: a second deploy makes a new release active [live, dogfood, cli]
`

func TestARerunThatPassesIsASuspectedFlakeAndAnIssueNeverAGreen(t *testing.T) {
	r := runFailedSpecRerun(t, redRoundLog, "dev-loop:  300s journey app-lifecycle || cli exit 0; log /var/tmp/dev-loop.x/state/logs/r.log", 0)
	if r.err != nil {
		t.Fatalf("the rerun failed: %v\n%s", r.err, r.out)
	}
	if r.devLoop != rerunSHA+" app-lifecycle || cli bind=yes" {
		t.Errorf("dev-loop.sh ran %q, want the commit, its failed journeys once each and the fixture bound", r.devLoop)
	}
	if got := states(r.statuses); got != "pending error" {
		t.Fatalf("staging/failed-spec-rerun went %q, want pending error:\n%s", got, r.out)
	}
	if last := r.statuses[1]["description"]; !strings.Contains(last, "suspected flake") || !strings.Contains(last, "app-lifecycle") {
		t.Errorf("the status does not call it a suspected flake of its journeys: %q", last)
	}
	if !strings.Contains(r.alarms, "raise suspected-flake-app-lifecycle") || !strings.Contains(r.alarms, "raise suspected-flake-cli") {
		t.Errorf("no issue was raised for each suspected flake:\n%s", r.alarms)
	}
}

func TestARerunThatFailsAgainSaysTheFailureReproduces(t *testing.T) {
	r := runFailedSpecRerun(t, redRoundLog, "dev-loop:  300s journey app-lifecycle || cli exit 1; log /var/tmp/dev-loop.x/state/logs/r.log", 1)
	if got := states(r.statuses); got != "pending failure" || !strings.Contains(r.statuses[1]["description"], "reproduced") {
		t.Errorf("staging/failed-spec-rerun went %q (%v), want pending failure saying it reproduced", got, r.statuses)
	}
	if r.alarms != "" {
		t.Errorf("a reproduced failure raised a flake issue:\n%s", r.alarms)
	}
}

func TestARerunThatDevLoopRefusedSaysItDidNotRun(t *testing.T) {
	r := runFailedSpecRerun(t, redRoundLog, "dev-loop: 1234567 does not hold 89abcde, the develop commit staging runs: rebase it on develop first", 2)
	if got := states(r.statuses); got != "pending error" || !strings.Contains(r.statuses[1]["description"], "not run") {
		t.Errorf("staging/failed-spec-rerun went %q (%v), want pending error saying it did not run", got, r.statuses)
	}
	if r.alarms != "" {
		t.Errorf("a rerun that never ran raised a flake issue:\n%s", r.alarms)
	}
}

func TestARoundWithNoFailedSpecIsNotRerun(t *testing.T) {
	r := runFailedSpecRerun(t, "validation of 89abcde stopped (exit 1)\n", "", 0)
	if r.err != nil {
		t.Fatalf("the rerun of a round with no failed spec failed: %v\n%s", r.err, r.out)
	}
	if r.devLoop != "" || len(r.statuses) != 0 {
		t.Errorf("a round with no failed spec was rerun: %q %v", r.devLoop, r.statuses)
	}
}
