// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package pgrestore

import (
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/deliveryrestore"
)

func TestHistoryEndsWhereTheCurrentTimelineBegan(t *testing.T) {
	// The history file of timeline 3, as PostgreSQL writes it.
	history := "1\t0/3000158\tno recovery target specified\n\n2\t0/5A0000A0\tno recovery target specified\n"
	got, err := parseHistory(history, 3)
	if err != nil {
		t.Fatal(err)
	}
	if want := (deliveryrestore.Position{Timeline: 2, LSN: 0x5A0000A0}); got != want {
		t.Errorf("replay end = %s, want %s", got, want)
	}
}

func TestHistoryThatSaysNothingSureIsAnError(t *testing.T) {
	for name, c := range map[string]struct {
		history  string
		timeline uint32
	}{
		"empty":                         {"", 2},
		"comments only":                 {"# nothing\n", 2},
		"no switch point":               {"1\n", 2},
		"switch point 0/0":              {"1\t0/0\tx\n", 2},
		"not a position":                {"1\tsome\tx\n", 2},
		"parent 0":                      {"0\t0/3000158\tx\n", 2},
		"ending on the current one":     {"1\t0/3000158\tx\n2\t0/4000000\tx\n", 2},
		"a timeline that goes back":     {"2\t0/3000158\tx\n1\t0/4000000\tx\n", 3},
		"a switch point that goes back": {"1\t0/5000000\tx\n2\t0/4000000\tx\n", 3},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := parseHistory(c.history, c.timeline); err == nil {
				t.Errorf("parsed %s, want an error", got)
			}
		})
	}
}

func TestWALFileNameGivesItsTimeline(t *testing.T) {
	tl, err := walFileTimeline("0000000A000000000000005A")
	if err != nil || tl != 10 {
		t.Errorf("timeline = %d, %v; want 10", tl, err)
	}
	for _, bad := range []string{"", "0000000A", "0000000G000000000000005A"} {
		if _, err := walFileTimeline(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}
