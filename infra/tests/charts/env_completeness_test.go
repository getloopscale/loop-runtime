// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// T1.1 of plan dev-public-env-config-completeness (umbrella).
//
// TestRuntimeEnvCompleteness checks the checked-in runtime manifest fixture
// and that every SECRET runtime var is materialized by a producer (ADR D4 /
// EC-1). Hermetic: reads only checked-in fixtures (no kubectl, no helm).
//
// Sub-tests:
//   - T2: anti-vacuity  — len(runtimeVars) >= MIN (parser-drop guard) [EC-2]
//   - T3: fixture sync  — manifest row count matches the producers / master-table floor [EC-5]
//   - T4: SECRET-materialization — every SECRET runtime var has a producer row [EC-1/D4]
package charts

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// minRuntimeVars is the anti-vacuity floor (EC-2). The current master
// table has 200 distinct (var,chart-section) runtime rows. We choose a
// floor of 150 — leaves slack for legitimate consolidation but FAILs
// loud if the parser silently drops > 25% of rows.
const minRuntimeVars = 150

// minSecretProducers is the floor on producer rows (EC-5 companion).
// The fixture authored from the master table covers 39 distinct SECRET
// runtime vars. Floor 30 leaves slack for legitimate consolidation while
// catching parser-drops of producers (orphan-FAIL canary).
const minSecretProducers = 30

// fixturesDir resolves loop-runtime/infra/tests/fixtures relative to this test
// file (`infra/tests/charts/`). Same convention as chartsRoot.
func fixturesDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.Abs(filepath.Join("..", "fixtures"))
	if err != nil {
		t.Fatalf("resolve fixtures dir: %v", err)
	}
	if _, err := os.Stat(d); err != nil {
		t.Fatalf("fixtures dir missing at %s: %v", d, err)
	}
	return d
}

// manifestRow is one parsed row of runtime-env-manifest.txt.
type manifestRow struct {
	Var     string
	Plane   string // CONFIG | SECRET
	Req     string // Y | when-X | N | — | Y(...) variants
	Section string // chart section, e.g. loop-console, loop-runtime-api, loop-runtime-{app,...}-operator
}

// parseManifest reads runtime-env-manifest.txt. Skips comments + blank
// lines. Returns rows in file order. Hermetic: no I/O outside the file.
func parseManifest(t *testing.T) []manifestRow {
	t.Helper()
	p := filepath.Join(fixturesDir(t), "runtime-env-manifest.txt")
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer f.Close()
	var rows []manifestRow
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			t.Fatalf("malformed manifest row %q (want VAR|plane|req|section)", line)
		}
		rows = append(rows, manifestRow{
			Var: parts[0], Plane: parts[1], Req: parts[2], Section: parts[3],
		})
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", p, err)
	}
	return rows
}

// parseSecretProducers reads secret-producers.txt. Returns set of VAR
// names that HAVE a producer row. A SECRET runtime var absent from this
// set is an orphan FAIL (D4 / EC-1).
func parseSecretProducers(t *testing.T) map[string]bool {
	t.Helper()
	p := filepath.Join(fixturesDir(t), "secret-producers.txt")
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer f.Close()
	have := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 {
			t.Fatalf("malformed producer row %q (want VAR|kind|id)", line)
		}
		have[parts[0]] = true
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %s: %v", p, err)
	}
	return have
}

// TestRuntimeEnvCompleteness composes the sub-tests. Per-sub-test
// failures Errorf (continue) so the full report shows every gap in one
// run; Fatalf is used only for unrecoverable parse errors.
func TestRuntimeEnvCompleteness(t *testing.T) {
	rows := parseManifest(t)

	// Sub-test T2 — anti-vacuity floor (EC-2). Run FIRST so a broken
	// parser FAILs loud before anything else.
	t.Run("AntiVacuityFloor", func(t *testing.T) {
		if len(rows) < minRuntimeVars {
			t.Fatalf("EC-2 floor breached: parsed %d runtime rows < min %d — parser silently dropped master-table rows", len(rows), minRuntimeVars)
		}
		t.Logf("EC-2 floor OK: %d rows >= %d", len(rows), minRuntimeVars)
	})

	producers := parseSecretProducers(t)

	// Sub-test T3 — fixture-sync companion floor (EC-5). The producer
	// fixture must cover the unique SECRET runtime vars; a producer
	// drop is itself an orphan FAIL.
	t.Run("ProducerFloor", func(t *testing.T) {
		if len(producers) < minSecretProducers {
			t.Fatalf("EC-5 producer floor breached: %d producer rows < min %d — secret-producers.txt drifted from master table", len(producers), minSecretProducers)
		}
		t.Logf("EC-5 producer floor OK: %d rows >= %d", len(producers), minSecretProducers)
	})

	// Sub-test T4 — SECRET materialization (EC-1 / D4). Every distinct
	// SECRET runtime VAR must have a producer row.
	t.Run("SecretMaterialization", func(t *testing.T) {
		seenSecret := map[string]bool{}
		var unproduced []string
		for _, r := range rows {
			if r.Plane != "SECRET" {
				continue
			}
			if seenSecret[r.Var] {
				continue
			}
			seenSecret[r.Var] = true
			if !producers[r.Var] {
				unproduced = append(unproduced, r.Var)
			}
		}
		sort.Strings(unproduced)
		if len(unproduced) > 0 {
			t.Errorf("EC-1/D4 unproduced SECRET runtime vars (no row in secret-producers.txt): %v", unproduced)
		}
	})
}
