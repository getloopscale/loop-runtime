// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"strings"
	"testing"
)

// #1428: LongestAppObjectName is the longest 63-character name the renderer makes for an app.
func TestLongestAppObjectName(t *testing.T) {
	cases := []struct {
		name, appType string
		progressive   bool
		want          string
	}{
		{"worker", ServiceTypeWorker, false, "shop-api"},
		{"worker, progressive", ServiceTypeWorker, true, "shop-api"},
		{"server", ServiceTypeServer, false, "tls-shop-api"},
		{"empty type is a server", "", false, "tls-shop-api"},
		{"server, progressive", ServiceTypeServer, true, "shop-api-canary"},
	}
	for _, c := range cases {
		if got := LongestAppObjectName("shop", "api", c.appType, c.progressive); got != c.want {
			t.Errorf("%s: LongestAppObjectName = %q, want %q", c.name, got, c.want)
		}
	}
}

// The longest project name leaves room for an app of one character in every mode.
func TestMaxProjectNameLeavesRoomForAOneCharacterApp(t *testing.T) {
	project := strings.Repeat("p", MaxProjectName)
	for _, progressive := range []bool{false, true} {
		if n := len(LongestAppObjectName(project, "a", ServiceTypeServer, progressive)); n > MaxAppObjectName {
			t.Errorf("progressive=%v: %d characters with a %d-character project", progressive, n, MaxProjectName)
		}
	}
	if n := len(LongestAppObjectName(project+"p", "a", ServiceTypeServer, true)); n <= MaxAppObjectName {
		t.Errorf("MaxProjectName is not the longest: a project one longer still fits (%d)", n)
	}
}

// What the renderer emits holds to the helper: at exactly MaxAppObjectName it renders, and no
// app label, Service or certificate Secret name passes MaxAppObjectName characters; one more
// character and the certificate Secret refuses to render.
func TestRenderedAppObjectNamesFitLongestAppObjectName(t *testing.T) {
	for _, progressive := range []bool{false, true} {
		input := baseInput()
		input.ProgressiveDelivery = progressive
		app := strings.Repeat("a", MaxAppObjectName-len(LongestAppObjectName(input.ProjectID, "", ServiceTypeServer, progressive)))
		if got := len(LongestAppObjectName(input.ProjectID, app, ServiceTypeServer, progressive)); got != MaxAppObjectName {
			t.Fatalf("progressive=%v: fixture makes %d characters, want %d", progressive, got, MaxAppObjectName)
		}
		input.Apps = []AppManifestInput{{Name: app, Type: ServiceTypeServer, Port: 8080, ImageRef: "reg/acme:1"}}
		docs, err := RenderDocs(input)
		if err != nil {
			t.Fatalf("progressive=%v: RenderDocs at the limit: %v", progressive, err)
		}
		for _, d := range docs {
			if d.Kind == "Service" && len(d.Name) > MaxAppObjectName {
				t.Errorf("progressive=%v: Service %s has %d characters", progressive, d.Name, len(d.Name))
			}
			if d.Kind == "Certificate" && d.Name != "tls-"+input.ProjectID+"-"+app {
				t.Errorf("progressive=%v: Certificate %s is not the Secret name the helper measures", progressive, d.Name)
			}
		}

		if !progressive {
			input.Apps[0].Name = app + "a"
			if _, err := RenderDocs(input); err == nil {
				t.Errorf("RenderDocs accepted a certificate Secret name past %d characters", MaxAppObjectName)
			}
		}
	}
}
