// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The goal for a red staging round is a candidate fix proven on staging within 30 minutes of the
// failure, at the median. infra/staging/red-to-green.py measures it from the validate logs the host
// keeps: for each spec that failed, the time from its failure to the first later round, official
// or dev, in which it passed.

// ginkgoFailed is a spec block as Ginkgo prints a failure at the given time ("06:59:14").
func ginkgoFailed(spec, at string) string {
	return "App lifecycle " + spec + " [live, dogfood, app-lifecycle]\n/checkout/journey_test.go:609\n" +
		"  [FAILED] in [It] - /checkout/journey_test.go:619 @ 12/31/26 " + at + ".178\n" +
		"• [FAILED] [80.057 seconds]\n" +
		"App lifecycle [It] " + spec + " [live, dogfood, app-lifecycle]\n/checkout/journey_test.go:609\n\n" +
		"  [FAILED] " + spec + ": not within 1m0s\n------------------------------\n"
}

// ginkgoPassed is a spec block as Ginkgo prints a pass, with a step stamped at the given time.
func ginkgoPassed(spec, at string) string {
	return "App lifecycle " + spec + " [live, dogfood, app-lifecycle]\n/checkout/journey_test.go:609\n" +
		"  STEP: " + spec + " @ 12/31/26 " + at + ".001\n• [4.029 seconds]\n------------------------------\n"
}

// writeRound writes a validate log whose round ended at end.
func writeRound(t *testing.T, path, body string, end time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, end, end); err != nil {
		t.Fatal(err)
	}
}

func TestRedToGreenCountsAFailureAsProvenByTheFirstLaterRoundItPassesIn(t *testing.T) {
	official, dev := t.TempDir(), filepath.Join(t.TempDir(), "dev-loop.abc", "state", "logs")
	day := func(clock string) time.Time {
		at, err := time.Parse(time.DateTime, "2026-12-31 "+clock)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	step4, step2 := "step 4: returns a line the app logged", "step 2: delivers two secrets"
	// The official round of aaaaaaa, planned from 06:50:24, fails step 4 at 06:59:14 and ends at
	// 07:26:53; it passed step 2 at 06:55, before anything failed.
	writeRound(t, filepath.Join(official, strings.Repeat("a", 40)+".validate.log"),
		"the journey groups start longest first by staging-journey-durations.json; the round is given 4814s, until 2026-12-31T08:10:38Z\n"+
			ginkgoPassed(step2, "06:55:00")+ginkgoFailed(step4, "06:59:14"), day("07:26:53"))
	// A dev round of a fix, from 07:10, fails step 2 at 07:15, passes step 4 and ends at 07:20:14,
	// before the official round. The official round, which started before 07:15, proves nothing of
	// the step 2 failure.
	writeRound(t, filepath.Join(dev, strings.Repeat("b", 40)+".validate.log"),
		ginkgoPassed(step4, "07:10:00")+ginkgoFailed(step2, "07:15:00"), day("07:20:14"))
	// The next official round passes both.
	writeRound(t, filepath.Join(official, strings.Repeat("c", 40)+".validate.log"),
		ginkgoPassed(step4, "09:10:00")+ginkgoPassed(step2, "09:11:00"), day("09:40:00"))
	// A spec that failed and that no round ran again.
	writeRound(t, filepath.Join(official, strings.Repeat("d", 40)+".validate.log"), "", day("05:00:00"))
	writeRound(t, filepath.Join(official, strings.Repeat("e", 40)+".validate.log"),
		strings.ReplaceAll(ginkgoFailed("step 9: renamed since", "04:10:00"), "[It]", "[BeforeAll]"), day("04:30:00"))

	cmd := exec.Command("python3", "-I", filepath.Join(repoRoot(), "infra", "staging", "red-to-green.py"), official, filepath.Dir(filepath.Dir(filepath.Dir(dev))))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("red-to-green.py failed: %v\n%s", err, out)
	}
	text := string(out)
	for _, want := range []string{
		// step 4: failed 06:59:14 in aaaaaaa, passed in the dev round of bbbbbbb at 07:20:14.
		"App lifecycle step 4: returns a line the app logged: failed 2026-12-31T06:59:14Z in aaaaaaa, proven 2026-12-31T07:20:14Z in bbbbbbb (dev), 21.0 min",
		// step 2 failed in the dev round only, and passed in the official round of ccccccc.
		"App lifecycle step 2: delivers two secrets: failed 2026-12-31T07:15:00Z in bbbbbbb, proven 2026-12-31T09:40:00Z in ccccccc (official), 145.0 min",
		"App lifecycle step 9: renamed since: failed 2026-12-31T04:10:00Z in eeeeeee, not run again since",
		"2 failures proven, median 83.0 min; 0 still open; 1 not run again",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("red-to-green.py printed no %q:\n%s", want, text)
		}
	}
}
