// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// exported returns the value of a counter's series by the value of its only label, or
// under "" for a counter without labels.
func exported(t *testing.T, name string) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]float64{}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			label := ""
			if len(m.GetLabel()) > 0 {
				label = m.GetLabel()[0].GetValue()
			}
			series[label] = m.GetCounter().GetValue()
		}
	}
	return series
}

// The stuck provisioning alert read a gauge nobody sets (#556). What a person has to know is
// that the checker gave up on a domain.
func TestAProvisioningTimeoutIsCounted(t *testing.T) {
	const name = "loop_runtime_domain_provisioning_timeouts_total"
	before, found := exported(t, name)[""]
	if !found {
		t.Fatalf("%s has no series before the first timeout", name)
	}
	store := newFakeDomainHealthStore()
	store.staleProvisioning = []ports.CustomDomain{{Domain: "slow.com", TenantID: "tn-1", Status: "provisioning"}}

	NewDomainHealthChecker(store, slog.Default(), DomainHealthCheckerConfig{Interval: time.Second}).
		checkProvisioningTimeout(context.Background())

	if got := exported(t, name)[""] - before; got != 1 {
		t.Errorf("counted %v timeouts, want 1", got)
	}
}

func TestHealthCheckerErrorsAreExportedBeforeTheFirstOne(t *testing.T) {
	series := exported(t, "loop_runtime_domain_health_checker_errors_total")
	for _, check := range []string{"app_removed", "auto_verify", "provisioning_timeout", "tls_expiry"} {
		if _, ok := series[check]; !ok {
			t.Errorf("no series for check %q; exported: %v", check, series)
		}
	}
}
