// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package wiringtest

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, a ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, a...))
}
func (r *recorder) Fatalf(format string, a ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, a...))
}

type deps struct {
	Enabled bool
	URL     string
	Timeout time.Duration
	Count   int
	Client  fmt.Stringer
	hidden  bool
}

// A zero setting fails, whatever its kind; interfaces, unexported fields and exempt fields do
// not.
func TestRequireScalarsSetReportsEveryZeroSetting(t *testing.T) {
	r := &recorder{}
	RequireScalarsSet(r, deps{URL: "set"}, map[string]string{"Count": "derived later"})
	got := strings.Join(r.errors, "\n")
	for _, want := range []string{"deps.Enabled", "deps.Timeout"} {
		if !strings.Contains(got, want) {
			t.Errorf("no error for %s: %q", want, got)
		}
	}
	if len(r.errors) != 2 {
		t.Errorf("errors = %q, want only Enabled and Timeout", r.errors)
	}
}

func TestRequireScalarsSetPassesWhenEverySettingIsSet(t *testing.T) {
	r := &recorder{}
	RequireScalarsSet(r, deps{Enabled: true, URL: "u", Timeout: time.Second, Count: 1}, nil)
	if len(r.errors) != 0 {
		t.Errorf("errors = %q, want none", r.errors)
	}
}
