// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// Preprod's alerts go to the same inbox and phone as staging's, so each one says which
// environment it comes from. The email lists the labels; ntfy's Alertmanager template shows
// the name and the summary and no label, so the summary carries it too.
func TestPreprodAlertsSayTheyComeFromPreprod(t *testing.T) {
	store := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "metrics-store", environmentOutputs("preprod")...)

	if got := dig(store, "alertmanager", "enabled"); got != true {
		t.Fatalf("alertmanager.enabled = %v: preprod delivers no alert", got)
	}
	if got := dig(store, "server", "global", "external_labels", "environment"); got != "preprod" {
		t.Errorf("external label environment = %v, want preprod on every alert the store sends", got)
	}
	groups, _ := dig(store, "serverFiles", "alerting_rules.yml", "groups").([]any)
	alerts := 0
	for _, g := range groups {
		rules, _ := dig(g, "rules").([]any)
		for _, r := range rules {
			name, ok := dig(r, "alert").(string)
			if !ok {
				continue
			}
			alerts++
			if summary, _ := dig(r, "annotations", "summary").(string); !strings.HasPrefix(summary, "[preprod] ") {
				t.Errorf("%s: summary = %q, want it to start with [preprod]", name, summary)
			}
		}
	}
	if alerts == 0 {
		t.Error("the store evaluates no alert, so this proves nothing")
	}
}
