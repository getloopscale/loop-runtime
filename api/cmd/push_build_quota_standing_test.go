// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/billinghttp"
	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
)

type pushStanding struct {
	st  standing.Standing
	err error
}

func (s pushStanding) AccountStanding(context.Context, string) (standing.Standing, error) {
	return s.st, s.err
}

// A push of a suspended Account builds nothing and the commit says why and where to pay
// (#1388), before the build count is read.
func TestPushBuildQuotaRefusesASuspendedAccount(t *testing.T) {
	counted := false
	quota := newPushBuildQuota(pushStanding{st: standing.Standing{State: standing.Suspended, Plan: "pro",
		GraceEndsAt: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}},
		&enforcement.PlanLimiter{}, func(context.Context, string) (int, error) { counted = true; return 0, nil },
		"https://app.example.test/billing")

	result, err := quota.CheckBuildQuota(context.Background(), "tn-1")

	if err != nil || result.Allowed {
		t.Fatalf("result %+v, %v; want a refusal", result, err)
	}
	if !strings.Contains(result.Message, "suspended") || result.UpgradeURL != "https://app.example.test/billing" {
		t.Fatalf("refusal %+v does not say the account is suspended and where to pay", result)
	}
	// The refusal is the commit status's description, which GitHub cuts at 140 characters:
	// what to do has to fit before the cut.
	if len(result.Message) > 140 || !strings.Contains(result.Message, "payment method") {
		t.Fatalf("refusal %q (%d characters) does not say to update the payment method within GitHub's 140", result.Message, len(result.Message))
	}
	if result.Code != billinghttp.AccountSuspendedCode {
		t.Fatalf("refusal code %q; want %s", result.Code, billinghttp.AccountSuspendedCode)
	}
	if counted {
		t.Fatal("the build count was read for a suspended account")
	}
}

// An unreadable standing fails the push check: a guess would build for a suspended account.
func TestPushBuildQuotaFailsOnAnUnreadableStanding(t *testing.T) {
	quota := newPushBuildQuota(pushStanding{err: errors.New("connection refused")},
		&enforcement.PlanLimiter{}, func(context.Context, string) (int, error) { return 0, nil }, "/billing")

	if _, err := quota.CheckBuildQuota(context.Background(), "tn-1"); err == nil {
		t.Fatal("an unreadable standing allowed the push")
	}
}
