// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
)

// The console lives under BaseDomain and tenant apps under PublicDomain, a zone of its own.
// A custom domain may sit under neither.
func TestCustomDomainsCannotClaimTheZoneTenantAppsAreServedFrom(t *testing.T) {
	v := customDomainValidator(config.Config{
		BaseDomain:   "staging.getloopscale.com",
		PublicDomain: "apps.staging.getloopscale.app",
	})

	for _, domain := range []string{
		"app.staging.getloopscale.com",
		"web-acme-production.apps.staging.getloopscale.app",
		"artifacts.staging.getloopscale.app",
	} {
		if err := v.Validate(domain); err == nil {
			t.Errorf("custom domain %q accepted; it is under a zone the platform serves", domain)
		}
	}
	if err := v.Validate("app.mycompany.dev"); err != nil {
		t.Errorf("custom domain app.mycompany.dev refused: %v", err)
	}
}
