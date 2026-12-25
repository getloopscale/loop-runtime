// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strings"
	"testing"
)

// Argo CD and OpenBao exist for real only on the deployed environment, so the checks against
// them that the api and pkg tests skipped in every CI job are validate journeys (#1368).
func TestStagingValidateSelectsTheArgoCDAndOpenBaoJourneys(t *testing.T) {
	script, _ := validateScript(t)
	journeys := regexp.MustCompile(`(?m)^JOURNEYS="\$\{VALIDATE_JOURNEYS:-([^}]*)\}"`).FindStringSubmatch(script)
	if journeys == nil {
		t.Fatal("infra/validate/validate.sh declares no default JOURNEYS")
	}
	selected := map[string]bool{}
	for _, label := range strings.Split(journeys[1], "||") {
		selected[strings.TrimSpace(label)] = true
	}
	for label, file := range map[string]string{
		"argocd-sync":          "journey_argocd_sync_live_test.go",
		"openbao-provisioning": "journey_openbao_provisioning_live_test.go",
	} {
		if !selected[label] {
			t.Errorf("JOURNEYS does not select %s", label)
		}
		spec := readRepoFile(t, "infra", "tests", "livetest", "dogfood", file)
		if !regexp.MustCompile(`Label\([^)]*"` + label + `"`).MatchString(spec) {
			t.Errorf("%s carries no %s label", file, label)
		}
		if regexp.MustCompile(`\bSkip\(`).MatchString(spec) {
			t.Errorf("the %s journey calls Skip: a step that cannot run must fail, not pass as skipped", label)
		}
	}
	staging := readRepoFile(t, "infra", "validate", "environments", "staging.sh")
	if !regexp.MustCompile(`(?m)^LOOP_RUNTIME_DOGFOOD_OPENBAO_INIT_FILE="\$\{OPENBAO_INIT_FILE:-/var/lib/loop-runtime-staging/openbao-init\.json\}"$`).MatchString(staging) {
		t.Error("staging.sh does not point openbao-provisioning at the init file infra/staging/openbao.sh writes")
	}
}
