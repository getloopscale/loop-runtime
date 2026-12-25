// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package auth

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// The forgery and the missing trust set alerts read the rate of this counter. Without a
// series before the first rejection, the first ones were never counted (#552).
func TestSignatureRejectionsAreExportedBeforeTheFirstOne(t *testing.T) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]bool{}
	for _, f := range families {
		if strings.HasSuffix(f.GetName(), "service_auth_signature_rejected_total") {
			for _, m := range f.GetMetric() {
				reasons[m.GetLabel()[0].GetValue()] = true
			}
		}
	}
	for _, want := range []signatureRejectReason{rejectInvalidSig, rejectNoTrustedKeys, rejectReplayNonce} {
		if !reasons[string(want)] {
			t.Errorf("no series for reason %q; exported: %v", want, reasons)
		}
	}
}

// The unsigned traffic alert reads the rate of outcome="absent" (#556).
func TestUnsignedTrafficIsExportedBeforeTheFirstRequest(t *testing.T) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "loop_runtime_service_auth_signature_present_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			if m.GetLabel()[0].GetValue() == "absent" {
				return
			}
		}
	}
	t.Error(`no series for outcome "absent"`)
}
