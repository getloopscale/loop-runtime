// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// The alerts read the rate of these counters. A series that starts at its first error has
// no rate, so that error raised nothing (#556).
func TestExternalSecretOutcomesAreExportedBeforeTheFirstOne(t *testing.T) {
	results := labelValues(t, "loop_runtime_secret_externalsecret_total", "result")
	for _, want := range []string{"success", "fail", "skip"} {
		if !results[want] {
			t.Errorf("no series for result %q; exported: %v", want, results)
		}
	}
}

func TestAReleaseExportsTheFailuresItsAlertsRead(t *testing.T) {
	ExportReleaseFailures("tn-series", "series-env")

	if !labelValues(t, "loop_runtime_release_signed_total", "environment")["series-env"] {
		t.Error("no signed=false series for the release's environment")
	}
	if !labelValues(t, "loop_runtime_release_attestation_save_fail_total", "environment")["series-env"] {
		t.Error("no attestation save failure series for the release's environment")
	}
}

func labelValues(t *testing.T, name, label string) map[string]bool {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]bool{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == label {
					values[l.GetValue()] = true
				}
			}
		}
	}
	return values
}
