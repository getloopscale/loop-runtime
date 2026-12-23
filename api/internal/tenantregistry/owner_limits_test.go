// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/getloopscale/loop-runtime/api/internal/validation"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// naming.MaxAppNameLength is the longest app name a deploy accepts: the repository length
// budget (naming.MaxTenantRepositoryPrefixLength) holds only if no longer app gets through.
func TestTheLongestAppNameIsTheOneDeploysAccept(t *testing.T) {
	longest := "a" + strings.Repeat("b", naming.MaxAppNameLength-1)
	if err := validation.ValidateAppName(longest); err != nil {
		t.Errorf("an app name of %d characters was refused: %v", len(longest), err)
	}
	if err := validation.ValidateAppName(longest + "c"); err == nil {
		t.Errorf("an app name of %d characters was accepted, longer than naming.MaxAppNameLength", len(longest)+1)
	}
}

// Every tenant the platform provisions gets sessions, the longest included: the session
// name must not push a long tenant id past the 64 characters STS accepts.
func TestTheLongestTenantGetsASession(t *testing.T) {
	s, f, _ := newSessions(t)
	tenant := "tn-" + strings.Repeat("t", naming.MaxTenantIDLength-len("tn-"))

	if _, err := s.Credentials(context.Background(), tenant, 0); err != nil {
		t.Fatalf("a tenant of %d characters got no session: %v", len(tenant), err)
	}
	if name := aws.ToString(f.inputs[0].RoleSessionName); len(name) > 64 {
		t.Errorf("RoleSessionName %q is %d characters, STS accepts at most 64", name, len(name))
	}
}

// Two tenant ids longer than a session name that start alike still get different session
// names, so CloudTrail tells them apart.
func TestLongTenantsGetDistinctSessionNames(t *testing.T) {
	a := "tn-" + strings.Repeat("t", naming.MaxTenantIDLength-len("tn-")-1) + "a"
	b := "tn-" + strings.Repeat("t", naming.MaxTenantIDLength-len("tn-")-1) + "b"
	if sessionName(a) == sessionName(b) || len(sessionName(a)) > 64 {
		t.Errorf("session names %q and %q: want distinct, at most 64 characters", sessionName(a), sessionName(b))
	}
	if sessionName("tn-0a1b") != "tn-0a1b" {
		t.Errorf("a short tenant's session name is %q, want the tenant itself", sessionName("tn-0a1b"))
	}
}
