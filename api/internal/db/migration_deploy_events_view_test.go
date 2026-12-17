// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package db_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// deployEventsViewDeadline is the first migration that may not exist while the deploy_events
// view does. Migration 000083 keeps the view so the pods of the release before keep working
// through a rollout or a rollback of the console alone (getloopscale/loop-databases#18). It
// is the expand half; a migration of a later release drops the view, and this deadline makes
// sure it does.
const deployEventsViewDeadline = 90

var migrationFile = regexp.MustCompile(`^(\d{6})_.*\.up\.sql$`)

// deployEventsViewOverdue answers an error when dir holds a migration at or past the
// deadline and no migration drops the view.
func deployEventsViewOverdue(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	latest, dropped := 0, false
	for _, e := range entries {
		m := migrationFile.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		latest = max(latest, n)
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		if strings.Contains(strings.ToLower(withoutSQLComments(string(data))), "drop view if exists deploy_events") {
			dropped = true
		}
	}
	if latest >= deployEventsViewDeadline && !dropped {
		return fmt.Errorf("migration %06d exists and none drops the deploy_events view of 000083: drop it (DROP VIEW IF EXISTS deploy_events) once every API and console pod reads platform_events", latest)
	}
	return nil
}

func TestTheDeployEventsViewIsDroppedBeforeItsDeadline(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	if err := deployEventsViewOverdue(filepath.Join(filepath.Dir(thisFile), "migrations")); err != nil {
		t.Fatal(err)
	}
}

func TestTheDeployEventsViewDeadlineCatchesAViewLeftBehind(t *testing.T) {
	write := func(dir, name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	left := t.TempDir()
	write(left, "000083_platform_events.up.sql", "CREATE VIEW deploy_events AS SELECT 1;")
	write(left, fmt.Sprintf("%06d_later.up.sql", deployEventsViewDeadline), "SELECT 1;")
	if deployEventsViewOverdue(left) == nil {
		t.Error("a migration at the deadline with the view still there passed")
	}
	commented := t.TempDir()
	write(commented, fmt.Sprintf("%06d_later.up.sql", deployEventsViewDeadline), "-- DROP VIEW IF EXISTS deploy_events;\nSELECT 1;")
	if deployEventsViewOverdue(commented) == nil {
		t.Error("a drop in a comment counted as the drop")
	}
	dropped := t.TempDir()
	write(dropped, fmt.Sprintf("%06d_drop.up.sql", deployEventsViewDeadline), "DROP VIEW IF EXISTS deploy_events;")
	if err := deployEventsViewOverdue(dropped); err != nil {
		t.Errorf("the drop at the deadline was refused: %v", err)
	}
}
