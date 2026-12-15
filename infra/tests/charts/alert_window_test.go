// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// The clusters scrape every minute unless a job asks for less. VaultAuditLogStalled took a
// rate over one minute, which holds one sample, so it could never fire; promtool does not
// show it, because its samples fall exactly on both ends of the range.
func TestRulesReadRangesOfAtLeastFourScrapes(t *testing.T) {
	const scrapeInterval = time.Minute
	dir := t.TempDir()
	renderStoreRules(t, dir)
	rules, err := alertsignals.Load(filepath.Join(dir, "rules"))
	if err != nil {
		t.Fatal(err)
	}
	short, err := alertsignals.ShortWindows(rules, 4*scrapeInterval)
	if err != nil {
		t.Fatal(err)
	}
	if len(short) > 0 {
		t.Errorf("these rules read a range shorter than %s:\n  %s", 4*scrapeInterval, strings.Join(short, "\n  "))
	}
}
