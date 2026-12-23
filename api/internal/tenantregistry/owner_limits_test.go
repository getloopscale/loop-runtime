// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"strings"
	"testing"
	"time"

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

// Provisioning accepts a tenant id with a run of hyphens, and so does ECR's repository name
// pattern: such a tenant gets sessions too.
func TestATenantWithARunOfHyphensGetsASession(t *testing.T) {
	s, _, _ := newSessions(t)
	if _, err := s.Credentials(context.Background(), "tn-a--b", 0); err != nil {
		t.Fatalf("tenant tn-a--b got no session: %v", err)
	}
}

// Sessions are assumed from the API's own role session (role chaining), which AWS caps at one
// hour: a longer duration is refused when the sessions are made, not at the first AssumeRole.
func TestSessionsRefuseADurationRoleChainingDoesNotAllow(t *testing.T) {
	if _, err := NewSessions(&fakeSTS{}, roleARN, time.Hour+time.Second); err == nil {
		t.Fatal("a session longer than one hour was accepted")
	}
	if _, err := NewSessions(&fakeSTS{}, roleARN, time.Hour); err != nil {
		t.Fatalf("a one hour session was refused: %v", err)
	}
}
