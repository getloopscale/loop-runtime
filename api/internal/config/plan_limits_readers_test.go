// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"slices"
	"strings"
	"testing"
)

// The readers of the plan limits route are service accounts, read as a comma-separated list.
func TestLoad_ReadsThePlanLimitsReaders(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_PLAN_LIMITS_READERS", " system:serviceaccount:loop-runtime-data-plane:loopdatabases , ,system:serviceaccount:a:b")
	got := Load().PlanLimitsReaders
	want := []string{"system:serviceaccount:loop-runtime-data-plane:loopdatabases", "system:serviceaccount:a:b"}
	if !slices.Equal(got, want) {
		t.Fatalf("PlanLimitsReaders = %v, want %v", got, want)
	}
}

// A reader that is not a service account (a user, a group, a bare name) is a boot error: the
// route authenticates workloads only, and a typo would otherwise lock the service out
// silently.
func TestLoad_RefusesAPlanLimitsReaderThatIsNotAServiceAccount(t *testing.T) {
	for _, reader := range []string{"loopdatabases", "system:serviceaccount:loopdatabases", "admin@getloopscale.com", "system:serviceaccounts:loop-runtime-data-plane"} {
		t.Setenv("LOOP_RUNTIME_PLAN_LIMITS_READERS", reader)
		err := Load().Validate()
		if err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_PLAN_LIMITS_READERS") {
			t.Errorf("reader %q: Validate() = %v, want an error naming LOOP_RUNTIME_PLAN_LIMITS_READERS", reader, err)
		}
	}
}

// The callers that may create a tenant are service accounts too, checked the same way.
func TestLoad_ReadsAndChecksTheTenantProvisioners(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_TENANT_PROVISIONERS", "system:serviceaccount:loop-runtime-system:loop-console")
	if got := Load().TenantProvisioners; !slices.Equal(got, []string{"system:serviceaccount:loop-runtime-system:loop-console"}) {
		t.Fatalf("TenantProvisioners = %v", got)
	}
	t.Setenv("LOOP_RUNTIME_TENANT_PROVISIONERS", "loop-console")
	if err := Load().Validate(); err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_TENANT_PROVISIONERS") {
		t.Fatalf("Validate() = %v, want an error naming LOOP_RUNTIME_TENANT_PROVISIONERS", err)
	}
}
