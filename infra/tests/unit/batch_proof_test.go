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

// A batch reached staging only after its merge, and a red official round then cost 4h45 at the
// median of 2026-12-25 to 2026-12-31. infra/staging/batch-proof.sh proves the head of a batch on
// staging before the merge: dev-loop.sh swaps the dev images of the components the batch changed
// and runs the journey groups its paths reach, and the result goes to staging/batch-proof on the
// commit. Only a proof of everything the batch changed is green.

type batchProofRun struct {
	out      string
	err      error
	statuses []map[string]string
	devLoop  string
}

// runBatchProof runs batch-proof.sh over a repository whose head adds changed on top of the
// commit staging runs, with dev-loop.sh, the registry and GitHub stood in for. devLoopExit is the
// stand-in round's exit code, and published says whether the dev images exist.
func runBatchProof(t *testing.T, changed map[string]string, devLoopExit int, published bool) batchProofRun {
	t.Helper()
	workflow, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "workflows", "release-artifacts.yml"))
	if err != nil {
		t.Fatal(err)
	}
	r := newArtifactsRepo(t, string(workflow))
	base := r.git("rev-parse", "HEAD")
	r.git("switch", "-q", "-c", "batch")
	r.commit(changed)
	sha := r.git("rev-parse", "HEAD")
	r.git("switch", "-q", "develop")

	stubs, record, state := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "handled"), []byte(base+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := "200"
	if !published {
		manifest = "404"
	}
	roundLog := filepath.Join(record, "round.validate.log")
	for name, body := range map[string]string{
		// GitHub's statuses are recorded; the registry answers a token and a manifest.
		"curl": fmt.Sprintf(`#!/usr/bin/env bash
url="" data=""
while (( $# )); do case "$1" in -d) data=$2; shift ;; http*) url=$1 ;; esac; shift; done
case "$url" in
  */statuses/*) echo "$data" >>%[1]q/statuses ;;
  */token*) echo '{"token":"t"}' ;;
  */manifests/*) [[ %[2]q == 200 ]] || exit 22 ;;
esac
`, record, manifest),
		"github-token": "#!/bin/sh\necho t\n",
		"dev-loop": fmt.Sprintf(`#!/usr/bin/env bash
echo "$*" >>%[1]q/dev-loop
echo "this round runs 2 of 13 journey groups, by the paths changed since abc1234" >%[2]q
echo "dev-loop:  300s journey impact exit %[3]d; log %[2]s"
exit %[3]d
`, record, roundLog, devLoopExit),
	} {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "batch-proof.sh"), sha)
	cmd.Env = append(os.Environ(),
		"PATH="+stubs+":"+os.Getenv("PATH"),
		"BATCH_PROOF_DEV_LOOP="+filepath.Join(stubs, "dev-loop"),
		"BATCH_PROOF_IMAGE_WAIT_SECONDS=0",
		"BATCH_PROOF_REPO="+r.dir,
		"BATCH_PROOF_DEPLOY_CHECKOUT="+r.dir,
		"BATCH_PROOF_DEPLOY_STATE="+state,
		"BATCH_PROOF_GITHUB_API=https://github.test",
		"BATCH_PROOF_GITHUB_TOKEN_CMD="+filepath.Join(stubs, "github-token"),
	)
	out, err := cmd.CombinedOutput()
	run := batchProofRun{out: string(out), err: err}
	if data, _ := os.ReadFile(filepath.Join(record, "dev-loop")); data != nil {
		run.devLoop = strings.TrimSpace(string(data))
	}
	data, _ := os.ReadFile(filepath.Join(record, "statuses"))
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		s := map[string]string{}
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			t.Fatalf("a posted status is not JSON: %q", line)
		}
		if s["context"] != "staging/batch-proof" {
			t.Errorf("batch-proof.sh posted %q, not staging/batch-proof", s["context"])
		}
		if len(s["description"]) > 140 {
			t.Errorf("a status is longer than GitHub takes: %q", s["description"])
		}
		run.statuses = append(run.statuses, s)
	}
	return run
}

func states(statuses []map[string]string) string {
	var out []string
	for _, s := range statuses {
		out = append(out, s["state"])
	}
	return strings.Join(out, " ")
}

func TestABatchThatChangesTheAPIIsProvenOnItsDevImagesAndTheGroupsItReaches(t *testing.T) {
	run := runBatchProof(t, map[string]string{"api/internal/x/x.go": "package x\n"}, 0, true)
	if run.err != nil {
		t.Fatalf("a batch whose journeys passed failed: %v\n%s", run.err, run.out)
	}
	if !strings.HasSuffix(run.devLoop, " impact api") {
		t.Errorf("dev-loop.sh ran %q, want the batch's head, the impact round and the api", run.devLoop)
	}
	if got := states(run.statuses); got != "pending success" {
		t.Fatalf("staging/batch-proof went %q, want pending success:\n%s", got, run.out)
	}
	if last := run.statuses[1]["description"]; !strings.Contains(last, "2 of 13 journey groups") {
		t.Errorf("the green proof does not say what it ran: %q", last)
	}
}

func TestABatchThatChangesOnlyJourneysRunsThemWithNoImage(t *testing.T) {
	run := runBatchProof(t, map[string]string{"infra/tests/livetest/dogfood/journey_x_live_test.go": "package dogfood\n"}, 0, false)
	if run.err != nil {
		t.Fatalf("a batch of journeys failed: %v\n%s", run.err, run.out)
	}
	if !strings.HasSuffix(run.devLoop, " impact") {
		t.Errorf("dev-loop.sh ran %q, want the impact round with no component", run.devLoop)
	}
	if got := states(run.statuses); got != "pending success" {
		t.Errorf("staging/batch-proof went %q, want pending success", got)
	}
}

// The dev cell swaps three images with kubectl set image and renders no chart: a batch that also
// changes what it cannot swap is not proven, even when its journeys pass, and the status says what
// stayed off staging.
func TestABatchWithAChartChangeIsNotGreenEvenWhenItsJourneysPass(t *testing.T) {
	run := runBatchProof(t, map[string]string{"api/internal/x/x.go": "package x\n", "charts/loop-runtime-api/values.yaml": "a: 1\n"}, 0, true)
	if run.err == nil {
		t.Errorf("a batch with a chart change exited 0:\n%s", run.out)
	}
	if got := states(run.statuses); got != "pending error" {
		t.Fatalf("staging/batch-proof went %q, want pending error:\n%s", got, run.out)
	}
	if last := run.statuses[1]["description"]; !strings.Contains(last, "charts") {
		t.Errorf("the status does not name what stayed off staging: %q", last)
	}
}

func TestABatchWhoseJourneysFailIsRed(t *testing.T) {
	run := runBatchProof(t, map[string]string{"api/internal/x/x.go": "package x\n"}, 1, true)
	if run.err == nil {
		t.Errorf("a batch whose journeys failed exited 0:\n%s", run.out)
	}
	if got := states(run.statuses); got != "pending failure" {
		t.Errorf("staging/batch-proof went %q, want pending failure", got)
	}
}

func TestABatchWithoutItsDevImagesIsNotRun(t *testing.T) {
	run := runBatchProof(t, map[string]string{"api/internal/x/x.go": "package x\n"}, 0, false)
	if run.err == nil {
		t.Errorf("a batch with no dev image exited 0:\n%s", run.out)
	}
	if run.devLoop != "" {
		t.Errorf("dev-loop.sh ran without the dev images: %q", run.devLoop)
	}
	if got := states(run.statuses); got != "pending error" || !strings.Contains(run.statuses[1]["description"], "dev-image") {
		t.Errorf("staging/batch-proof went %q (%v), want pending error naming dev-image.yml", got, run.statuses)
	}
}
