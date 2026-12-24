// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
	"github.com/getloopscale/loop-runtime/api/internal/db"
)

// accountSubscriptionQuery reads the subscription of the Account of tenant $1, whatever its
// status: an Account has one (UNIQUE(account_id)), and the standing decides what each
// status means. It needs the cross-tenant pool, as every plan lookup (PlanLimitsStore).
const accountSubscriptionQuery = `SELECT status, plan, delinquent_since FROM subscriptions
	WHERE account_id = (SELECT account_id FROM tenants WHERE id = $1)`

// scanner is the row both pool flavours return.
type scanner interface{ Scan(dest ...any) error }

// readAccountStanding evaluates the row accountSubscriptionQuery returned. No row is an
// Account that never subscribed, which the policy answers as Starter in good standing;
// found says whether a row was there.
func readAccountStanding(row scanner, policy standing.Policy, now time.Time, tenantID string) (st standing.Standing, found bool, err error) {
	var status, plan string
	var since *time.Time
	err = row.Scan(&status, &plan, &since)
	if errors.Is(err, db.ErrNoRows) || errors.Is(err, pgx.ErrNoRows) {
		st, err = policy.Evaluate(nil, now)
		return st, false, err
	}
	if err != nil {
		return standing.Standing{}, false, fmt.Errorf("account standing of tenant %s: %w", tenantID, err)
	}
	sub := &standing.Subscription{Status: standing.Status(status), Plan: plan}
	if since != nil {
		sub.DelinquentSince = *since
	}
	st, err = policy.Evaluate(sub, now)
	if err != nil {
		return standing.Standing{}, true, fmt.Errorf("account standing of tenant %s: %w", tenantID, err)
	}
	return st, true, nil
}
