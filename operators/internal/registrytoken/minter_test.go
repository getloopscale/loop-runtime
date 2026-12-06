// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func newTestMinter(stsClient *fakeSTS, registry *fakeECR) *Minter {
	return &Minter{
		STS:              stsClient,
		NewECR:           registry.factory,
		RoleARN:          testRoleARN,
		Scope:            stagingScope(),
		WebIdentityToken: func() (string, error) { return "projected-sa-token", nil },
	}
}

// The token is minted with credentials narrowed to the tenant: STS gets the role, the
// projected service account token and the tenant's session policy, and ECR is called with
// the session credentials STS returned, never with the pod's own.
func TestMinter_MintsWithTheTenantsSessionCredentials(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	stsClient := &fakeSTS{}
	registry := &fakeECR{password: "pw", endpoint: "https://localhost:9597", lifetime: 12 * time.Hour, now: func() time.Time { return now }}

	token, err := newTestMinter(stsClient, registry).Mint(context.Background(), "tn-a")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if token.Password != "pw" || !token.ExpiresAt.Equal(now.Add(12*time.Hour)) {
		t.Errorf("token = %+v, want the registry's", token)
	}
	if len(stsClient.calls) != 1 {
		t.Fatalf("STS called %d times, want once", len(stsClient.calls))
	}
	call := stsClient.calls[0]
	wantPolicy, _ := stagingScope().SessionPolicy("tn-a")
	if aws.ToString(call.Policy) != wantPolicy {
		t.Errorf("session policy = %s, want %s", aws.ToString(call.Policy), wantPolicy)
	}
	if aws.ToString(call.RoleArn) != testRoleARN {
		t.Errorf("role = %s, want %s", aws.ToString(call.RoleArn), testRoleARN)
	}
	if aws.ToString(call.WebIdentityToken) != "projected-sa-token" {
		t.Error("STS was not given the projected service account token")
	}
	if aws.ToString(call.RoleSessionName) != "registry-token-tn-a" {
		t.Errorf("session name = %s, want registry-token-tn-a", aws.ToString(call.RoleSessionName))
	}
	if len(registry.credsSeen) != 1 || registry.credsSeen[0].SessionToken != "session-token" {
		t.Errorf("ECR credentials = %+v, want the STS session's", registry.credsSeen)
	}
}

func TestMinter_RefusesAnInvalidTenantBeforeCallingAWS(t *testing.T) {
	stsClient := &fakeSTS{}
	registry := &fakeECR{now: time.Now}
	_, err := newTestMinter(stsClient, registry).Mint(context.Background(), "tn-a/*")
	if !errors.Is(err, ErrInvalidTenant) {
		t.Errorf("error = %v, want ErrInvalidTenant", err)
	}
	if len(stsClient.calls) != 0 || len(registry.credsSeen) != 0 {
		t.Error("AWS was called for an invalid tenant")
	}
}

func TestMinter_SessionNameStaysWithinSTSLimits(t *testing.T) {
	stsClient := &fakeSTS{}
	registry := &fakeECR{password: "pw", endpoint: "https://r", lifetime: time.Hour, now: time.Now}
	tenant := strings.Repeat("a", 63)
	if _, err := newTestMinter(stsClient, registry).Mint(context.Background(), tenant); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if got := aws.ToString(stsClient.calls[0].RoleSessionName); len(got) > 64 {
		t.Errorf("session name %q is %d characters, STS allows 64", got, len(got))
	}
}

func TestMinter_PropagatesAWSErrors(t *testing.T) {
	boom := errors.New("sts unavailable")
	_, err := newTestMinter(&fakeSTS{err: boom}, &fakeECR{now: time.Now}).Mint(context.Background(), "tn-a")
	if !errors.Is(err, boom) {
		t.Errorf("error = %v, want it to wrap the STS error", err)
	}
	registryErr := errors.New("ecr unavailable")
	_, err = newTestMinter(&fakeSTS{}, &fakeECR{err: registryErr, now: time.Now}).Mint(context.Background(), "tn-a")
	if !errors.Is(err, registryErr) {
		t.Errorf("error = %v, want it to wrap the ECR error", err)
	}
}
