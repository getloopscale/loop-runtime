// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package planlimits

import (
	"errors"
	"net/http"
	"testing"
)

// The answer is the limit the engine enforces: the account's override raises a plan's hard
// limit, never lowers it, never caps an unlimited one, and leaves the soft limit alone.
func TestHandlerAnswersTheEffectiveLimitUnderAnAccountOverride(t *testing.T) {
	s := &fakeStore{
		tenants: map[string]string{"tn-1": ""},
		limits: map[string]map[string]Limit{"starter": {
			"projects":     {Hard: ptr(1)},
			"seats":        {Hard: ptr(3), Soft: ptr(2)},
			"environments": {Hard: ptr(3)},
			"tenants":      {},
		}},
		overrides: map[string]map[string]int64{"tn-1": {
			"projects": 4, "seats": 6, "environments": 2, "tenants": 9,
		}},
	}
	rec, answer := get(t, s, "tn-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	hard := func(metric string) *int64 { return answer.Limits[metric].Hard }
	if got := hard("projects"); got == nil || *got != 4 {
		t.Errorf("projects = %v, want the override 4 over the plan's 1", got)
	}
	if got := answer.Limits["seats"]; got.Hard == nil || *got.Hard != 6 || got.Soft == nil || *got.Soft != 2 {
		t.Errorf("seats = %+v, want hard 6 and the plan's soft 2", got)
	}
	if got := hard("environments"); got == nil || *got != 3 {
		t.Errorf("environments = %v, want the plan's 3: an override of 2 never lowers it", got)
	}
	if got := hard("tenants"); got != nil {
		t.Errorf("tenants = %v, want unlimited: an override never caps an unlimited plan", *got)
	}
}

// A metric the plan has no row for is denied by every check (the 0 sentinel); the override
// is then the limit, as PlanLimiter reads it.
func TestHandlerAnswersTheOverrideOfAMetricThePlanHasNoRowFor(t *testing.T) {
	s := &fakeStore{
		tenants:   map[string]string{"tn-1": "pro"},
		limits:    map[string]map[string]Limit{"pro": proLimits},
		overrides: map[string]map[string]int64{"tn-1": {"tenants": 2}},
	}
	rec, answer := get(t, s, "tn-1")
	if got := answer.Limits["tenants"].Hard; rec.Code != http.StatusOK || got == nil || *got != 2 {
		t.Fatalf("status %d, tenants = %v; want 200 and the override 2", rec.Code, got)
	}
}

func TestHandlerAnswers500WhenTheOverridesCannotBeRead(t *testing.T) {
	s := &fakeStore{
		tenants:     map[string]string{"tn-1": "pro"},
		limits:      map[string]map[string]Limit{"pro": proLimits},
		overrideErr: errors.New("db down"),
	}
	rec, _ := get(t, s, "tn-1")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rec.Code)
	}
}
