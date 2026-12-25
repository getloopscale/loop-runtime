// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package standing says what an Account's Stripe subscription allows its workloads to do
// (getloopscale/loop-runtime#1388). It is the one place that maps a subscription status to
// a plan and a standing: the render paths, the gates, metering and the billing page read it
// instead of each filtering subscriptions by status.
//
// Stripe is the source of truth of the subscription. loop-console's webhook mirrors it into
// the subscriptions table, and the database sets delinquent_since when the status becomes
// past_due or unpaid (migration 000102). This package decides what the mirror means, so the
// grace period is a rule of the platform, written and tested here, not a setting of a
// dashboard.
package standing

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Status is a Stripe subscription status, as subscriptions.status stores it.
type Status string

// The statuses of a Stripe subscription (https://docs.stripe.com/billing/subscriptions/overview).
const (
	Active            Status = "active"
	Trialing          Status = "trialing"
	PastDue           Status = "past_due"
	Unpaid            Status = "unpaid"
	Canceled          Status = "canceled"
	Incomplete        Status = "incomplete"
	IncompleteExpired Status = "incomplete_expired"
	Paused            Status = "paused"
)

// StripeStatuses is every status Stripe sends, and every status the mirror accepts.
var StripeStatuses = []Status{Active, Trialing, PastDue, Unpaid, Canceled, Incomplete, IncompleteExpired, Paused}

// Delinquent reports whether a renewal of the subscription failed and is not paid yet: the
// statuses delinquent_since is set for.
func (s Status) Delinquent() bool { return s == PastDue || s == Unpaid }

// ChangedChannel is the PostgreSQL channel a commit that changes a subscription's status or
// plan notifies, with the account id as the payload (migration 000102). delinquent_since
// changes only with the status.
const ChangedChannel = "loop_runtime_billing_standing"

// State is what the Account's workloads may do.
type State string

const (
	// Good: the plan applies in full.
	Good State = "good"
	// Grace: a renewal failed and the grace period runs. The plan still applies, and the
	// owner is told the date the grace period ends.
	Grace State = "grace"
	// Suspended: the grace period ended unpaid. The workloads are held at zero and their
	// routes answer a neutral page; data is kept.
	Suspended State = "suspended"
	// Lapsed: the paid plan ended (canceled, or a trial paused without a payment method).
	// The Account is on Starter, and is suspended while what it runs exceeds Starter's
	// limits, until it scales down or subscribes again.
	Lapsed State = "lapsed"
)

// starterPlan is the plan of an Account without a paid subscription.
const starterPlan = "starter"

// Subscription is the mirror's row of an Account. DelinquentSince is the zero time when the
// row has none.
type Subscription struct {
	Status          Status
	Plan            string
	DelinquentSince time.Time
}

// Standing is what the subscription allows. Plan is the plan the Account is entitled to:
// the render paths and the gates use it. GraceEndsAt is set while delinquent.
type Standing struct {
	State       State
	Plan        string
	GraceEndsAt time.Time
}

// RefusesChanges reports whether the Account is refused builds, deploys and every change to
// what runs. A suspended Account keeps its data and may still delete what it has.
func (s Standing) RefusesChanges() bool { return s.State == Suspended }

// Source answers the standing of a tenant's Account. store.PlanLimitsStore implements it,
// over the cross-tenant pool.
type Source interface {
	AccountStanding(ctx context.Context, tenantID string) (Standing, error)
}

// Policy is the grace period a delinquent Account has before its suspension.
type Policy struct{ grace time.Duration }

// NewPolicy returns the policy with the given grace period, which must be positive.
func NewPolicy(grace time.Duration) (Policy, error) {
	if grace <= 0 {
		return Policy{}, fmt.Errorf("standing: the grace period must be positive, got %s", grace)
	}
	return Policy{grace: grace}, nil
}

// Evaluate returns the standing of an Account at now. A nil subscription is an Account that
// never subscribed: Starter, in good standing.
//
// A row the mirror never holds (an unknown status, a delinquent row without
// delinquent_since, a paid one with it, a row without a plan) is an error, never a guess:
// a guess would suspend a paying customer or serve one who stopped paying.
func (p Policy) Evaluate(sub *Subscription, now time.Time) (Standing, error) {
	if p.grace <= 0 {
		return Standing{}, errors.New("standing: the policy has no grace period; build it with NewPolicy")
	}
	if sub == nil {
		return Standing{State: Good, Plan: starterPlan}, nil
	}
	if sub.Plan == "" {
		return Standing{}, fmt.Errorf("standing: a %q subscription without a plan", sub.Status)
	}
	if delinquent := !sub.DelinquentSince.IsZero(); delinquent != sub.Status.Delinquent() {
		return Standing{}, fmt.Errorf("standing: a %q subscription with delinquent_since set=%t", sub.Status, delinquent)
	}
	switch sub.Status {
	case Active, Trialing:
		return Standing{State: Good, Plan: sub.Plan}, nil
	case PastDue, Unpaid:
		end := sub.DelinquentSince.Add(p.grace)
		if now.Before(end) {
			return Standing{State: Grace, Plan: sub.Plan, GraceEndsAt: end}, nil
		}
		return Standing{State: Suspended, Plan: sub.Plan, GraceEndsAt: end}, nil
	case Canceled, Paused:
		return Standing{State: Lapsed, Plan: starterPlan}, nil
	case Incomplete, IncompleteExpired:
		// The first payment never went through, so the paid plan was never granted.
		return Standing{State: Good, Plan: starterPlan}, nil
	default:
		return Standing{}, fmt.Errorf("standing: %q is not a Stripe subscription status", sub.Status)
	}
}
