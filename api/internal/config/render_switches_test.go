// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"errors"
	"testing"
)

func TestLoadProgressiveDeliveryIsOnUnlessExplicitlyDisabled(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true},
		{"true", true},
		{"yes", true},
		{"false", false},
		{"FALSE", false},
		{" 0 ", false},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			t.Setenv("LOOP_RUNTIME_PROGRESSIVE_DELIVERY", tc.value)

			cfg := Load()

			if cfg.ProgressiveDelivery != tc.want {
				t.Fatalf("LOOP_RUNTIME_PROGRESSIVE_DELIVERY=%q: ProgressiveDelivery = %v, want %v", tc.value, cfg.ProgressiveDelivery, tc.want)
			}
		})
	}
}

func TestLoadLeanResourcesIsOffUnlessExplicitlyEnabled(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", false},
		{"false", false},
		{"no", false},
		{"off", false},
		{"true", true},
		{"TRUE", true},
		{" 1 ", true},
	} {
		t.Run("value="+tc.value, func(t *testing.T) {
			t.Setenv("LOOP_RUNTIME_LEAN_RESOURCES", tc.value)

			cfg := Load()

			if cfg.LeanResources != tc.want {
				t.Fatalf("LOOP_RUNTIME_LEAN_RESOURCES=%q: LeanResources = %v, want %v", tc.value, cfg.LeanResources, tc.want)
			}
		})
	}
}

// A process does not start without progressive delivery until the cell operator prunes the
// HPA of its own an app had before it creates the canonical ScaledObject (#1212): the error
// names the variable, the reason and the issue.
func TestValidateRefusesToStartWithoutProgressiveDelivery(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_PROGRESSIVE_DELIVERY", "false")
	err := Load().Validate()
	if !errors.Is(err, ErrDirectDeliveryRefused) {
		t.Fatalf("Validate without progressive delivery: %v, want the refusal", err)
	}
	const want = "LOOP_RUNTIME_PROGRESSIVE_DELIVERY=false is refused until the cell operator prunes before it creates (#1212)"
	if err.Error() != want {
		t.Fatalf("the refusal says %q, want %q", err.Error(), want)
	}

	t.Setenv("LOOP_RUNTIME_PROGRESSIVE_DELIVERY", "true")
	if err := Load().Validate(); errors.Is(err, ErrDirectDeliveryRefused) {
		t.Fatalf("Validate with progressive delivery refused it: %v", err)
	}
}
