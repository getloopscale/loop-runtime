// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"errors"
	"testing"
)

func TestTheScaleConfigurationContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		ok   bool
	}{
		{"a fixed count", `{"app":"web","replicas":3}`, true},
		{"autoscaling on cpu", `{"app":"web","min_replicas":1,"max_replicas":4,"target_cpu_pct":70}`, true},
		{"autoscaling to zero", `{"app":"web","min_replicas":0,"max_replicas":2}`, true},
		{"no app", `{"replicas":3}`, false},
		{"both modes", `{"app":"web","replicas":3,"min_replicas":1,"max_replicas":4}`, false},
		{"no mode", `{"app":"web"}`, false},
		{"a negative count", `{"app":"web","replicas":-1}`, false},
		{"a minimum above the maximum", `{"app":"web","min_replicas":3,"max_replicas":2}`, false},
		{"autoscaling with no maximum", `{"app":"web","min_replicas":1}`, false},
		{"an unknown field", `{"app":"web","replicas":3,"bogus":1}`, false},
		{"a field out of canonical order", `{"replicas":3,"app":"web"}`, false},
		{"two JSON values", `{"app":"web","replicas":3}{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckOperationConfiguration(DeliveryOperationScale, []byte(tc.raw))
			if tc.ok && err != nil {
				t.Fatalf("refused %s: %v", tc.raw, err)
			}
			if !tc.ok && !errors.Is(err, ErrDeliveryInvalidRequest) {
				t.Fatalf("%s: got %v, want a refusal wrapping ErrDeliveryInvalidRequest", tc.raw, err)
			}
		})
	}
}

func TestThePauseConfigurationNamesItsOwnKind(t *testing.T) {
	for _, tc := range []struct {
		kind DeliveryOperationKind
		raw  string
		ok   bool
	}{
		{DeliveryOperationPause, `{"paused":true}`, true},
		{DeliveryOperationResume, `{"paused":false}`, true},
		{DeliveryOperationPause, `{"paused":false}`, false},
		{DeliveryOperationResume, `{"paused":true}`, false},
		{DeliveryOperationPause, `{"paused":"yes"}`, false},
		{DeliveryOperationPause, `{}`, false},
		{DeliveryOperationPause, `{"paused":true,"bogus":1}`, false},
		{DeliveryOperationPause, `{ "paused": true }`, false},
	} {
		err := CheckOperationConfiguration(tc.kind, []byte(tc.raw))
		if tc.ok && err != nil {
			t.Errorf("%s %s refused: %v", tc.kind, tc.raw, err)
		}
		if !tc.ok && !errors.Is(err, ErrDeliveryInvalidRequest) {
			t.Errorf("%s %s: got %v, want a refusal wrapping ErrDeliveryInvalidRequest", tc.kind, tc.raw, err)
		}
	}
}

func TestTheCanonicalFormsAreWhatTheCheckAccepts(t *testing.T) {
	three, one, four := 3, 1, 4
	for _, tc := range []struct {
		kind DeliveryOperationKind
		raw  []byte
		err  error
	}{
		{kind: DeliveryOperationScale},
		{kind: DeliveryOperationPause},
		{kind: DeliveryOperationResume},
	} {
		switch tc.kind {
		case DeliveryOperationScale:
			tc.raw, tc.err = CanonicalScaleConfiguration(ScaleConfiguration{App: "web", Replicas: &three})
			if tc.err == nil {
				err := CheckOperationConfiguration(tc.kind, tc.raw)
				if err != nil {
					t.Errorf("canonical fixed scale %s refused: %v", tc.raw, err)
				}
			}
			auto, err := CanonicalScaleConfiguration(ScaleConfiguration{App: "web", MinReplicas: &one, MaxReplicas: &four})
			if err != nil {
				t.Fatalf("canonical autoscaling: %v", err)
			}
			if err := CheckOperationConfiguration(tc.kind, auto); err != nil {
				t.Errorf("canonical autoscaling %s refused: %v", auto, err)
			}
		default:
			tc.raw, tc.err = CanonicalPauseConfiguration(tc.kind)
			if tc.err == nil {
				if err := CheckOperationConfiguration(tc.kind, tc.raw); err != nil {
					t.Errorf("canonical %s %s refused: %v", tc.kind, tc.raw, err)
				}
			}
		}
		if tc.err != nil {
			t.Errorf("canonical %s: %v", tc.kind, tc.err)
		}
	}
	if _, err := CanonicalPauseConfiguration(DeliveryOperationScale); err == nil {
		t.Error("a pause configuration was made for a scale")
	}
	if _, err := CanonicalScaleConfiguration(ScaleConfiguration{App: "web"}); err == nil {
		t.Error("a scale configuration with no mode was made")
	}
}
