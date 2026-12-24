// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"reflect"
	"testing"
	"time"
)

var testConfig = Config{Releases: 6, MaxComponents: 3, MaxFaults: 2}

func TestGenerateReplaysFromTheSeed(t *testing.T) {
	for seed := range uint64(50) {
		a, b := Generate(seed, testConfig), Generate(seed, testConfig)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("seed %d gave two sequences:\n%s\n%s", seed, a, b)
		}
	}
	if reflect.DeepEqual(Generate(1, testConfig).Releases, Generate(2, testConfig).Releases) {
		t.Fatal("seeds 1 and 2 gave the same sequence")
	}
}

// Every release has components with distinct names, sorted, and a snapshot the cell parses;
// every fault hits a distinct write the release is sure to send.
func TestGeneratedReleasesAreDeliverable(t *testing.T) {
	p := Params{Namespace: "env", Image: "localhost/backend:test"}
	for seed := range uint64(200) {
		seq := Generate(seed, testConfig)
		var active []Component
		for _, r := range seq.Releases {
			if len(r.Components) == 0 || len(r.Components) > testConfig.MaxComponents {
				t.Fatalf("%s: %d components", seq, len(r.Components))
			}
			for i := 1; i < len(r.Components); i++ {
				if r.Components[i-1].Name >= r.Components[i].Name {
					t.Fatalf("%s: components not sorted by distinct names", seq)
				}
			}
			if _, err := Snapshot(p, r); err != nil {
				t.Fatalf("%s: %v", seq, err)
			}
			bound := MinWrites(active, r)
			for i, f := range r.Faults {
				if f.Write < 1 || f.Write > bound || i > 0 && r.Faults[i-1].Write >= f.Write {
					t.Fatalf("%s: fault %s outside 1..%d or not increasing", seq, f, bound)
				}
			}
			if !r.Fails() {
				active = r.Components
			}
		}
	}
}

// Over many seeds the sequences take every step the property is about: a failed release, a
// root reused, a component removed and one renamed, a change of scale, and every fault kind.
func TestGeneratedSequencesCoverEveryStep(t *testing.T) {
	seen := map[string]bool{}
	for seed := range uint64(200) {
		seq := Generate(seed, testConfig)
		var prev []Component
		for _, r := range seq.Releases {
			if r.Fails() {
				seen["failure"] = true
			}
			for _, f := range r.Faults {
				seen[string(f.Kind)] = true
			}
			for _, c := range r.Components {
				if r.collides(c) {
					seen["collision"] = true
				}
				for _, p := range prev {
					switch {
					case p.Digest() == c.Digest():
						seen["reuse"] = true
					case p.Name == c.Name && p.Scale != c.Scale:
						seen["scale"] = true
					case p.Name != c.Name && p.Template == c.Template && p.Scale == c.Scale && !named(r.Components, p.Name):
						seen["rename"] = true
					}
				}
			}
			for _, p := range prev {
				if !named(r.Components, p.Name) {
					seen["removal"] = true
				}
			}
			if !r.Fails() {
				prev = r.Components
			}
		}
	}
	for _, want := range []string{"failure", "collision", "reuse", "scale", "rename", "removal",
		string(FaultRefuse), string(FaultLoseAnswer), string(FaultCrashBeforeAnswer), string(FaultCrashAfterAnswer)} {
		if !seen[want] {
			t.Errorf("no sequence of 200 seeds has a %s", want)
		}
	}
}

func named(cs []Component, name string) bool {
	for _, c := range cs {
		if c.Name == name {
			return true
		}
	}
	return false
}

func TestNoSequenceRunsInTheCronWindow(t *testing.T) {
	for _, tc := range []struct {
		at   string
		runs bool
	}{
		{"2026-12-31T22:59:59Z", true}, {"2026-12-31T23:00:00Z", false}, {"2027-01-01T00:02:00Z", false},
		{"2027-01-01T00:05:00Z", true}, {"2027-06-01T00:02:00Z", true},
	} {
		at, err := time.Parse(time.RFC3339, tc.at)
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckOutsideTheCronWindow(at); (err == nil) != tc.runs {
			t.Errorf("at %s: %v, want runs %t", tc.at, err, tc.runs)
		}
	}
}
