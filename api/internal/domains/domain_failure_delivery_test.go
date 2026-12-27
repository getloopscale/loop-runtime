// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// A domain of an environment registered for delivery that fails asks for the change without
// it: the failed change stays the environment's list otherwise, and the next deploy routes it.
func TestADeliveredDomainThatFailsAsksForTheChangeWithoutIt(t *testing.T) {
	// Arrange
	provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
	changes := &deliveryChanges{answer: stateOf("failed")}
	provisioner.WithDeliveryDomainChanges(changes)

	// Act
	provisioner.ProcessOnce(context.Background())

	// Assert
	if store.updatedFailures["example.com"] == "" {
		t.Fatalf("failures = %v, want the domain failed", store.updatedFailures)
	}
	if !slices.Equal(changes.asked, []ports.DomainChangeStep{ports.DomainChangeAdd, ports.DomainChangeRemove}) {
		t.Fatalf("asked = %v, want the add, then the change without the domain", changes.asked)
	}
}

// The same holds for a domain the health checker fails: one that waited too long in
// provisioning, and an active one whose app the running release no longer has.
func TestADeliveredDomainTheHealthCheckerFailsAsksForTheChangeWithoutIt(t *testing.T) {
	t.Run("provisioning timed out", func(t *testing.T) {
		store := newFakeDomainHealthStore()
		store.staleProvisioning = []ports.CustomDomain{{Domain: "slow.com", TenantID: "tn-1", Status: "provisioning"}}
		changes := &deliveryChanges{}
		checker := NewDomainHealthChecker(store, slog.Default(), DomainHealthCheckerConfig{Interval: time.Second})
		checker.WithDeliveryDomainChanges(changes)

		checker.checkProvisioningTimeout(context.Background())

		if !slices.Equal(changes.asked, []ports.DomainChangeStep{ports.DomainChangeRemove}) {
			t.Fatalf("asked = %v, want the change without the domain", changes.asked)
		}
	})
	t.Run("app removed", func(t *testing.T) {
		store := newFakeDomainHealthStore()
		store.activeDomains = []ports.CustomDomain{activeDomainOfApp("app")}
		changes := &deliveryChanges{}
		checker := checkerOver(store, fakeDeployedApps{apps: []string{"web"}, found: true})
		checker.WithDeliveryDomainChanges(changes)

		checker.failDomainsOfRemovedApps(context.Background())

		if !slices.Equal(changes.asked, []ports.DomainChangeStep{ports.DomainChangeRemove}) {
			t.Fatalf("asked = %v, want the change without the domain", changes.asked)
		}
	})
}
