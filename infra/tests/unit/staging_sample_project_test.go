// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// sampleProjectJourneys read the `sample` project, which the staging GitHub App deploys
// from the fixture repository getloopscale/staging-fixture-app (#414). Until staging had
// that App they were left out of the validate, and most of them were sketches that
// called Skip.
var sampleProjectJourneys = map[string]string{
	"j06": "journey_j06_live_test.go",
	"j08": "journey_j08_live_test.go",
	"j09": "journey_j09_live_test.go",
	"j17": "journey_j17_live_test.go",
	"j19": "journey_j19_live_test.go",
	"j20": "journey_j20_live_test.go",
	"j21": "journey_j21_live_test.go",
	"j23": "journey_j23_live_test.go",
	"j25": "journey_j25_live_test.go",
}

func TestStagingValidateSelectsTheSampleProjectJourneys(t *testing.T) {
	journeys := validateJourneys(t)
	for label, file := range sampleProjectJourneys {
		selected := false
		for _, j := range journeys {
			if j == label {
				selected = true
			}
		}
		if !selected {
			t.Errorf("JOURNEYS does not select %s, so no deploy runs it", label)
		}
		spec, err := os.ReadFile(filepath.Join(repoRoot(), "infra/tests/livetest/dogfood", file))
		if err != nil {
			t.Fatalf("no spec for %s: %v", label, err)
		}
		if !regexp.MustCompile(`Label\([^)]*"` + label + `"`).Match(spec) {
			t.Errorf("%s carries no %s label: the filter would select nothing of it", file, label)
		}
		if regexp.MustCompile(`\bSkip\(`).Match(spec) {
			t.Errorf("%s calls Skip: a scenario that cannot run must fail, not pass as skipped", file)
		}
	}
}

// The validation tenant may use the App's installation only once the binding is in the
// database. The product binds it after a GitHub user authorizes the App in a browser,
// which no unattended run can do, so the validate writes the binding itself before the
// journeys, as it writes the plan.
func TestStagingValidateBindsTheFixtureInstallationBeforeTheJourneys(t *testing.T) {
	h := newValidateHarness(t)

	out, err := h.validate(validatedSHA)

	if err != nil {
		t.Fatalf("validate failed: %v\n%s", err, out)
	}
	log := h.log()
	bind, suite := strings.Index(log, "installation bound for the tenant of seeded-token"), strings.Index(log, "jwt=seeded-token")
	if bind < 0 || suite < 0 || bind > suite {
		t.Errorf("the installation step must run with the seeded token and before the suite; log:\n%s", log)
	}
}

func TestStagingValidateReportsFailureWhenTheInstallationCannotBeBound(t *testing.T) {
	h := newValidateHarness(t)
	h.bindExit = "1"

	out, err := h.validate(validatedSHA)

	if err == nil {
		t.Fatalf("a failed installation step exited 0\n%s", out)
	}
	if got := strings.Join(h.validateStatuses(), ","); got != "staging/validate=pending,staging/validate=failure" {
		t.Errorf("statuses %s, want pending then failure", got)
	}
	if strings.Contains(h.log(), "jwt=seeded-token") {
		t.Errorf("the suite ran without the fixture installation bound; log:\n%s", h.log())
	}
}

// The journeys push to the fixture with a deploy key kept on the host, and find the
// repository and the branch of its open pull request in the environment.
func TestStagingValidateGivesTheSuiteTheFixtureRepository(t *testing.T) {
	script, _ := validateScript(t)
	for _, name := range []string{
		"LOOP_RUNTIME_DOGFOOD_FIXTURE_REPO",
		"LOOP_RUNTIME_DOGFOOD_FIXTURE_KEY_FILE",
		"LOOP_RUNTIME_DOGFOOD_FIXTURE_PREVIEW_PR",
	} {
		if !regexp.MustCompile(`(?m)^export ` + name + `=`).MatchString(script) {
			t.Errorf("validate.sh does not export %s", name)
		}
	}
}

// Deleting a project leaves its repository connected (#456), so the validate disconnects
// the fixture from the `sample` project of every other identity before it deletes that
// project. On 77f3c2b, the first run whose `sample` journeys acted as their own identity,
// the project of the validation identity was deleted, the fixture stayed connected to it,
// and every `sample` journey failed on 409 REPO_ALREADY_LINKED.
func TestStagingValidateDisconnectsTheFixtureFromOtherIdentitiesBeforeDeletingTheirProject(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(cloud.Close)
	h := newValidateHarness(t)
	h.extraEnv = append(h.extraEnv,
		"LOOP_RUNTIME_DOGFOOD_CLOUD_URL="+cloud.URL,
		"VALIDATE_BIND_CMD=release_the_fixture")
	// The fake seed writes the validation identity's token only; the others get one each.
	for _, name := range []string{"sample", "cli", "mcp", "webhooks", "pair", "probe"} {
		dir := filepath.Join(h.state, "validate", "identities", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "jwt"), []byte("token-of-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	out, err := h.validate(validatedSHA)

	if err != nil {
		t.Fatalf("validate failed: %v\n%s\nlog:\n%s", err, out, h.log())
	}
	mu.Lock()
	defer mu.Unlock()
	got := strings.Join(requests, "\n")
	disconnect := strings.Index(got, "DELETE /engine/api/v1/projects/sample/connect Bearer seeded-token")
	remove := strings.Index(got, "DELETE /engine/api/v1/projects/sample Bearer seeded-token")
	if disconnect < 0 || remove < 0 || disconnect > remove {
		t.Errorf("the fixture is not disconnected before the project is deleted; requests:\n%s", got)
	}
	if strings.Contains(got, "token-of-sample") {
		t.Errorf("the fixture was taken from the identity of the sample journeys; requests:\n%s", got)
	}
	if !strings.Contains(h.log(), "disconnected the fixture from the sample project of identity validate") {
		t.Errorf("the log does not say the fixture was disconnected:\n%s", h.log())
	}
}
