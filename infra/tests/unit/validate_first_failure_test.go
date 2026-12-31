// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A journey that failed was known only when the whole round ended: on b6f0221 the spec failed at
// 06:59:14 and staging/validate turned red at 07:26:53, and in the eleven red rounds from
// 2026-12-25 to 2026-12-31 that wait was 11 to 45 minutes. The service logs were only read then,
// too. validate.sh now posts staging/first-failure as soon as a group prints a failed spec, with
// an evidence bundle for that group next to the validate log, while the round goes on.

// The secrets the failing group's output and the service logs carry in announcedFailureRound.
var plantedInEvidence = []string{
	"ghs_PlantedInstallationToken0123456789",
	"a.eyJ0ZW5hbnRfaWQiOiJ0bi14In0.c",
	"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJwbGFudGVkIn0.c2lnbmF0dXJlLXBsYW50ZWQ",
	"ory_st_PlantedSessionToken0123456789",
}

// announcedFailureRound is a suite whose app-lifecycle group prints a failed spec as Ginkgo does,
// then waits up to ten seconds for staging/first-failure before any group ends. It records in
// $RECORD/announced whether the status came while the round still ran.
const announcedFailureRound = `mkdir -p "$STATE_DIR/validate"
echo 'a.eyJ0ZW5hbnRfaWQiOiJ0bi14In0.c' >"$STATE_DIR/validate/jwt"
for i in "${!JOURNEY_GROUPS[@]}"; do [[ "${JOURNEY_GROUPS[i]}" != *app-lifecycle* ]] || failing=$i; done
cat >"$JOURNEY_GROUPS_WORK_DIR/$failing.out" <<'OUT'
App lifecycle step 4: returns a line the app logged on the runtime log stream [live, dogfood, app-lifecycle]
/checkout/infra/tests/livetest/dogfood/journey_app_lifecycle_live_test.go:609
  [FAILED] in [It] - /checkout/infra/tests/livetest/dogfood/journey_app_lifecycle_live_test.go:619 @ 12/31/26 06:59:14.178
• [FAILED] [80.057 seconds]
App lifecycle [It] step 4: returns a line the app logged on the runtime log stream [live, dogfood, app-lifecycle]
/checkout/infra/tests/livetest/dogfood/journey_app_lifecycle_live_test.go:609

  [FAILED] step 4: the line arrives on GET /projects/staging-validate/logs/stream: not within 1m0s
  Authorization: Bearer ghs_PlantedInstallationToken0123456789 jwt=a.eyJ0ZW5hbnRfaWQiOiJ0bi14In0.c
------------------------------
OUT
for _ in $(seq 100); do
  grep -q 'staging/first-failure' "$RECORD/statuses" 2>/dev/null && { echo yes >"$RECORD/announced"; break; }
  sleep 0.1
done
for i in "${!JOURNEY_GROUPS[@]}"; do
  code=0; [[ "$i" != "$failing" ]] || code=1
  echo "$code 3" >"$JOURNEY_GROUPS_WORK_DIR/$i.result"
done
echo "  [FAIL] App lifecycle [It] step 4: returns a line the app logged on the runtime log stream [live, dogfood, app-lifecycle]"
exit 1
`

// postedStatuses are the commit statuses a run posted, in order.
func postedStatuses(t *testing.T, run validateRun) []map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(run.dir, "statuses"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		s := map[string]string{}
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			t.Fatalf("a posted status is not JSON: %q: %v", line, err)
		}
		out = append(out, s)
	}
	return out
}

// bundleFiles are the files under dir, by path relative to it.
func bundleFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		files[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("no evidence bundle in %s: %v", dir, err)
	}
	return files
}

func TestAFailedSpecIsAnnouncedWithItsEvidenceWhileTheRoundRuns(t *testing.T) {
	run := roundRun(t, "staging", announcedFailureRound, "VALIDATE_FIRST_FAILURE_POLL_SECONDS=0.2",
		"PLANTED_IN_LOGS=Authorization: Bearer "+plantedInEvidence[2]+" session="+plantedInEvidence[3])
	if run.err == nil {
		t.Fatalf("a round with a failed journey exited 0:\n%s", run.out)
	}
	if _, err := os.Stat(filepath.Join(run.dir, "announced")); err != nil {
		t.Fatalf("staging/first-failure was not posted while the failing group still ran:\n%s", run.stagingLog)
	}
	var first map[string]string
	for _, s := range postedStatuses(t, run) {
		if s["context"] == "staging/first-failure" {
			first = s
		}
	}
	if first["state"] != "failure" || !strings.Contains(first["description"], "App lifecycle") || !strings.Contains(first["description"], "step 4") {
		t.Errorf("staging/first-failure does not name the failed spec and step: %v", first)
	}
	if len(first["description"]) > 140 {
		t.Errorf("staging/first-failure is longer than GitHub takes: %q", first["description"])
	}
	// One bundle, for the one group that failed, numbered as the log numbers the groups.
	bundles, _ := filepath.Glob(filepath.Join(run.dir, "state", "logs", validatedSHA+".evidence", "group-*"))
	if len(bundles) != 1 {
		t.Fatalf("want one evidence bundle, for the failed group; got %v\n%s", bundles, run.stagingLog)
	}
	bundle := bundles[0]
	files := bundleFiles(t, bundle)
	if !strings.Contains(files["journey.log"], "not within 1m0s") {
		t.Errorf("the bundle has not the group's output: %q", files["journey.log"])
	}
	if !strings.Contains(files["failure.txt"], "App lifecycle [It] step 4") || !strings.Contains(files["failure.txt"], "not within 1m0s") {
		t.Errorf("the bundle's summary does not name the spec and its failure: %q", files["failure.txt"])
	}
	for _, want := range []string{
		"services/core.loop-runtime-system.loop-runtime-api-7f-a.log",
		"services/cell-0.loop-runtime-tn-x-web-production.loop-runtime-api-7f-a.log",
		"events/core.loop-runtime-system.txt",
		"events/cell-0.loop-runtime-tn-x-web-production.txt",
	} {
		if _, ok := files[want]; !ok {
			t.Errorf("the bundle has no %s; it has %v", want, keys(files))
		}
	}
	for name, text := range files {
		for _, secret := range plantedInEvidence {
			if strings.Contains(text, secret) {
				t.Errorf("the bundle's %s keeps %q", name, secret)
			}
		}
	}
	if info, err := os.Stat(bundle); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the bundle is not private: %v %v", info, err)
	}
	if !strings.Contains(run.stagingLog, bundle) {
		t.Errorf("the validate log does not say where the bundle is:\n%s", run.stagingLog)
	}
	var final string
	for _, s := range postedStatuses(t, run) {
		if s["context"] == "staging/validate" {
			final = s["state"]
		}
	}
	if final != "failure" {
		t.Errorf("the round's staging/validate ended %q, want failure", final)
	}
}

func TestAPassingRoundAnnouncesNoFailure(t *testing.T) {
	run := roundRun(t, "staging", passingRound, "VALIDATE_FIRST_FAILURE_POLL_SECONDS=0.2")
	if run.err != nil {
		t.Fatalf("a passing round failed: %v\n%s", run.err, run.out)
	}
	for _, s := range postedStatuses(t, run) {
		if s["context"] == "staging/first-failure" {
			t.Errorf("a passing round posted %v", s)
		}
	}
	if _, err := os.Stat(filepath.Join(run.dir, "state", "logs", validatedSHA+".evidence")); !os.IsNotExist(err) {
		t.Errorf("a passing round left an evidence bundle: %v", err)
	}
}
