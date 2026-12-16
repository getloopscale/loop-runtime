// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

type downNonceStore struct{}

func (downNonceStore) Claim(context.Context, string, string) error {
	return errors.New("dial tcp 10.0.0.1:6379: connection refused")
}

// A store outage refuses the request, and it is the platform's failure: 503 and its own
// counter, not a 401 that ends the user's session and reads as an attack (#579).
func TestASignedRequestIsRefusedAsUnavailableWhileTheNonceStoreIsDown(t *testing.T) {
	f := newV2Fixture(t, Config{NonceStore: downNonceStore{}})
	r := serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV2(t, r, f.consolePriv, "loop-console")
	errorsBefore := testutil.ToFloat64(serviceAuthNonceStoreErrors)
	replaysBefore := testutil.ToFloat64(serviceAuthSignatureRejected.WithLabelValues(string(rejectReplayNonce)))

	if code := f.serve(r); code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", code)
	}
	if f.seen != nil {
		t.Error("the handler ran for a request nobody could check for replay")
	}
	if got := testutil.ToFloat64(serviceAuthNonceStoreErrors) - errorsBefore; got != 1 {
		t.Errorf("nonce store errors grew by %v, want 1", got)
	}
	if got := testutil.ToFloat64(serviceAuthSignatureRejected.WithLabelValues(string(rejectReplayNonce))) - replaysBefore; got != 0 {
		t.Errorf("the outage counted as %v replays", got)
	}
}
