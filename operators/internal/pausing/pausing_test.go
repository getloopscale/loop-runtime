// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package pausing

import (
	"context"
	"strings"
	"testing"
)

// A resume goes back to the app's Service or to the interceptor, never elsewhere: the route
// of a resumed app leads to what it led to before the pause.
func TestResumeRefusesARouteBackToAnyOtherService(t *testing.T) {
	app := App{Namespace: "ns", Name: "web", IngressRoute: "web", EntryPoint: "websecure", Paused: "paused", Interceptor: "interceptor"}
	for _, back := range []string{"paused", "other", ""} {
		_, err := Mode{}.Resume(context.Background(), app, back)
		if err == nil || !strings.Contains(err.Error(), "neither its Service nor the interceptor") {
			t.Errorf("Resume to %q: %v, want a refusal", back, err)
		}
	}
}
