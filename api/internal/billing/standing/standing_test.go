// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package standing_test

import (
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/billing/standing"
)

const grace = 14 * 24 * time.Hour

var since = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func policy(t *testing.T) standing.Policy {
	t.Helper()
	p, err := standing.NewPolicy(grace)
	if err != nil {
		t.Fatalf("NewPolicy(%s): %v", grace, err)
	}
	return p
}

func TestEvaluate_EachStripeStatus(t *testing.T) {
	inGrace := since.Add(grace - time.Second)
	for _, tc := range []struct {
		name string
		sub  *standing.Subscription
		now  time.Time
		want standing.Standing
	}{
		{"no subscription is the Starter plan in good standing",
			nil, inGrace, standing.Standing{State: standing.Good, Plan: "starter"}},
		{"active keeps its plan",
			&standing.Subscription{Status: standing.Active, Plan: "pro"}, inGrace,
			standing.Standing{State: standing.Good, Plan: "pro"}},
		{"trialing keeps its plan",
			&standing.Subscription{Status: standing.Trialing, Plan: "team"}, inGrace,
			standing.Standing{State: standing.Good, Plan: "team"}},
		{"past_due within the grace period keeps its plan",
			&standing.Subscription{Status: standing.PastDue, Plan: "pro", DelinquentSince: since}, inGrace,
			standing.Standing{State: standing.Grace, Plan: "pro", GraceEndsAt: since.Add(grace)}},
		{"unpaid within the grace period keeps its plan: the owner was told the date",
			&standing.Subscription{Status: standing.Unpaid, Plan: "pro", DelinquentSince: since}, inGrace,
			standing.Standing{State: standing.Grace, Plan: "pro", GraceEndsAt: since.Add(grace)}},
		{"past_due once the grace period ends is suspended on its plan",
			&standing.Subscription{Status: standing.PastDue, Plan: "pro", DelinquentSince: since}, since.Add(grace),
			standing.Standing{State: standing.Suspended, Plan: "pro", GraceEndsAt: since.Add(grace)}},
		{"unpaid once the grace period ends is suspended on its plan",
			&standing.Subscription{Status: standing.Unpaid, Plan: "team", DelinquentSince: since}, since.Add(grace + time.Hour),
			standing.Standing{State: standing.Suspended, Plan: "team", GraceEndsAt: since.Add(grace)}},
		{"canceled lapses to Starter",
			&standing.Subscription{Status: standing.Canceled, Plan: "pro"}, inGrace,
			standing.Standing{State: standing.Lapsed, Plan: "starter"}},
		{"paused lapses to Starter",
			&standing.Subscription{Status: standing.Paused, Plan: "pro"}, inGrace,
			standing.Standing{State: standing.Lapsed, Plan: "starter"}},
		{"incomplete never granted its plan",
			&standing.Subscription{Status: standing.Incomplete, Plan: "pro"}, inGrace,
			standing.Standing{State: standing.Good, Plan: "starter"}},
		{"incomplete_expired never granted its plan",
			&standing.Subscription{Status: standing.IncompleteExpired, Plan: "pro"}, inGrace,
			standing.Standing{State: standing.Good, Plan: "starter"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := policy(t).Evaluate(tc.sub, tc.now)
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Evaluate = %+v; want %+v", got, tc.want)
			}
		})
	}
}

// The grace period ends at an instant: one nanosecond before it the account is still in
// grace, at it the account is suspended.
func TestEvaluate_TheGracePeriodEndsAtItsInstant(t *testing.T) {
	sub := &standing.Subscription{Status: standing.PastDue, Plan: "pro", DelinquentSince: since}
	end := since.Add(grace)

	before, err := policy(t).Evaluate(sub, end.Add(-time.Nanosecond))
	if err != nil || before.State != standing.Grace {
		t.Fatalf("one nanosecond before the end: %+v, %v; want grace", before, err)
	}
	at, err := policy(t).Evaluate(sub, end)
	if err != nil || at.State != standing.Suspended {
		t.Fatalf("at the end: %+v, %v; want suspended", at, err)
	}
}

// A row the mirror should never hold is an error, never a guess: a guessed standing
// suspends a paying customer or serves one who stopped paying.
func TestEvaluate_RefusesWhatTheMirrorNeverHolds(t *testing.T) {
	for _, tc := range []struct {
		name string
		sub  standing.Subscription
	}{
		{"a status Stripe does not have", standing.Subscription{Status: "overdue", Plan: "pro"}},
		{"an empty status", standing.Subscription{Plan: "pro"}},
		{"past_due without delinquent_since", standing.Subscription{Status: standing.PastDue, Plan: "pro"}},
		{"unpaid without delinquent_since", standing.Subscription{Status: standing.Unpaid, Plan: "pro"}},
		{"active with delinquent_since", standing.Subscription{Status: standing.Active, Plan: "pro", DelinquentSince: since}},
		{"canceled with delinquent_since", standing.Subscription{Status: standing.Canceled, Plan: "pro", DelinquentSince: since}},
		{"active without a plan", standing.Subscription{Status: standing.Active}},
		{"past_due without a plan", standing.Subscription{Status: standing.PastDue, DelinquentSince: since}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := tc.sub
			if got, err := policy(t).Evaluate(&sub, since); err == nil {
				t.Fatalf("Evaluate = %+v, nil; want an error", got)
			}
		})
	}
}

func TestNewPolicy_RefusesAGracePeriodThatIsNotPositive(t *testing.T) {
	for _, g := range []time.Duration{0, -time.Second} {
		if _, err := standing.NewPolicy(g); err == nil {
			t.Errorf("NewPolicy(%s) = nil error; want a refusal", g)
		}
	}
}

func TestStatus_DelinquentIsPastDueAndUnpaidOnly(t *testing.T) {
	for _, s := range standing.StripeStatuses {
		want := s == standing.PastDue || s == standing.Unpaid
		if got := s.Delinquent(); got != want {
			t.Errorf("%s.Delinquent() = %t; want %t", s, got, want)
		}
	}
	if len(standing.StripeStatuses) != 8 {
		t.Fatalf("StripeStatuses has %d statuses; Stripe has 8", len(standing.StripeStatuses))
	}
}

// A Policy built without NewPolicy has no grace period, and would suspend every delinquent
// Account at once.
func TestEvaluate_RefusesAPolicyBuiltWithoutNewPolicy(t *testing.T) {
	sub := &standing.Subscription{Status: standing.PastDue, Plan: "pro", DelinquentSince: since}
	if got, err := (standing.Policy{}).Evaluate(sub, since); err == nil {
		t.Fatalf("Evaluate = %+v, nil; want an error", got)
	}
}
