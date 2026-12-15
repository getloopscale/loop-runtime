// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The provisioning SLO reads {result!="success"}: with no failure series before the first
// failure, the first one was never counted (#552).
func TestDomainProvisioningExportsBothResultsBeforeTheFirstDomain(t *testing.T) {
	if n := testutil.CollectAndCount(DomainProvisioningDuration); n != 2 {
		t.Errorf("%d series, want success and failure", n)
	}
}

func TestSigningExportsBothResultsBeforeTheFirstBuild(t *testing.T) {
	if n := testutil.CollectAndCount(CosignSignTotal); n != 2 {
		t.Errorf("%d loop_runtime_cosign_sign_total series, want success and failure", n)
	}
	if n := testutil.CollectAndCount(CosignSignErrors); n != 2 {
		t.Errorf("%d loop_runtime_cosign_sign_errors_total series, want fulcio and other", n)
	}
}

func TestAttestationExportsBothRekorResultsBeforeTheFirstRelease(t *testing.T) {
	if n := testutil.CollectAndCount(ReleaseAttestationRekorURLPersist); n != 2 {
		t.Errorf("%d loop_runtime_release_attestation_rekor_url_null_total series, want null and populated", n)
	}
}
