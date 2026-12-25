// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"fmt"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
)

// accountSubscriptionQuery reads the subscription of the Account of tenant $1, whatever its
// status, and the database's clock: an Account has at most one (UNIQUE(account_id)), and
// the standing decides what each status means. The row is always there, with a NULL
// status when the Account never subscribed. The grace period is measured on now(), the
// clock that set delinquent_since, so every replica answers the same standing at the
// deadline whatever its own clock says. It needs the cross-tenant pool, as every plan
// lookup (PlanLimitsStore).
const accountSubscriptionQuery = `SELECT s.status, s.plan, s.delinquent_since, now()
	FROM (SELECT 1) AS one
	LEFT JOIN subscriptions s ON s.account_id = (SELECT account_id FROM tenants WHERE id = $1)`

// scanner is the row both pool flavours return.
type scanner interface{ Scan(dest ...any) error }

// readAccountStanding evaluates the row accountSubscriptionQuery returned. A NULL status is
// an Account that never subscribed, which the policy answers as Starter in good standing;
// found says whether it has a subscription.
func readAccountStanding(row scanner, policy standing.Policy, tenantID string) (st standing.Standing, found bool, err error) {
	var status, plan *string
	var since *time.Time
	var now time.Time
	if err = row.Scan(&status, &plan, &since, &now); err != nil {
		return standing.Standing{}, false, fmt.Errorf("account standing of tenant %s: %w", tenantID, err)
	}
	if status == nil {
		st, err = policy.Evaluate(nil, now)
		return st, false, err
	}
	if plan == nil {
		return standing.Standing{}, true, fmt.Errorf("account standing of tenant %s: a subscription without a plan", tenantID)
	}
	sub := &standing.Subscription{Status: standing.Status(*status), Plan: *plan}
	if since != nil {
		sub.DelinquentSince = *since
	}
	st, err = policy.Evaluate(sub, now)
	if err != nil {
		return standing.Standing{}, true, fmt.Errorf("account standing of tenant %s: %w", tenantID, err)
	}
	return st, true, nil
}
