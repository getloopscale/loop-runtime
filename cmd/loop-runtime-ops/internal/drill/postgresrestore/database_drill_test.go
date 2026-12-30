// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"
)

type drillRow struct {
	value string
	at    time.Time
}

// drillFake is a cluster with a clock: every row remembers when it was committed, and a
// copy out of the recovered cluster brings the rows committed by the target time. A
// database's shape (owner, grants, limit, settings) is what the drill sets on it and what
// the take-over copies. ignoreTarget makes the copy bring everything back, as a recovery
// that ignored the target would; skipTakeOver makes the restored database keep the shape
// it was created with.
type drillFake struct {
	source Source
	clock  time.Time
	dbs    map[string][]drillRow
	shapes map[string]string
	// all keeps every row ever committed, as the archive does.
	all          map[string][]drillRow
	target       time.Time
	ignoreTarget bool
	skipTakeOver bool
}

func newDrillFake() *drillFake {
	return &drillFake{
		source: newDatabaseFake().source,
		clock:  time.Date(2026, 12, 4, 6, 40, 0, 200_000_000, time.UTC),
		dbs:    map[string][]drillRow{"db_customer1": nil, "db_customer2": nil},
		shapes: map[string]string{},
		all:    map[string][]drillRow{},
	}
}

func (f *drillFake) Source(context.Context) (Source, error)               { return f.source, nil }
func (f *drillFake) HasCompletedBackup(context.Context) (bool, error)     { return true, nil }
func (f *drillFake) LatestBackupStart(context.Context) (time.Time, error) { return time.Time{}, nil }
func (f *drillFake) BackupBefore(context.Context, time.Time) (bool, error) {
	return true, nil
}
func (f *drillFake) Apply(context.Context, []byte) error           { return nil }
func (f *drillFake) Phase(context.Context, string) (string, error) { return healthyPhase, nil }
func (f *drillFake) Delete(context.Context, string) error          { return nil }

func (f *drillFake) SQL(_ context.Context, pod, database, query string) (string, error) {
	fields := strings.Fields(query)
	switch {
	case strings.HasPrefix(query, "DO $restore$"):
		if !f.skipTakeOver {
			db := strings.TrimSuffix(query[strings.Index(query, "datname = '")+11:], "')")
			db = db[:strings.Index(db, "'")]
			f.shapes[RestoringName(db)] = f.shapes[db]
		}
	case strings.Contains(query, "FROM pg_database WHERE datname LIKE"):
		var names []string
		for name := range f.dbs {
			if !strings.HasPrefix(name, "db_drill") {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		return strings.Join(names, " "), nil
	case strings.Contains(query, "FROM pg_database WHERE datname = '"):
		name := query[strings.Index(query, "= '")+3 : strings.LastIndex(query, "'")]
		if _, ok := f.dbs[name]; ok {
			return "1", nil
		}
		return "0", nil
	case strings.HasPrefix(query, "SELECT concat_ws"):
		name := query[strings.LastIndex(query, "= '")+3 : strings.LastIndex(query, "'")]
		return f.shapes[name], nil
	case strings.Contains(query, "count(DISTINCT (encoding"):
		return "1", nil
	case strings.HasPrefix(query, "DROP DATABASE"):
		name := fields[2]
		if name == "IF" {
			name = fields[4]
		}
		delete(f.dbs, name)
		delete(f.shapes, name)
	case strings.HasPrefix(query, "CREATE DATABASE "):
		f.dbs[fields[2]] = nil
		f.shapes[fields[2]] = "postgres | {postgres=CTc/postgres} | -1 |  | t"
	case strings.Contains(query, " RENAME TO "):
		from, to := fields[2], fields[5]
		f.dbs[to], f.shapes[to] = f.dbs[from], f.shapes[from]
		delete(f.dbs, from)
		delete(f.shapes, from)
	case strings.HasPrefix(query, "ALTER DATABASE") && strings.Contains(query, "SET work_mem"):
		f.shapes[fields[2]] = "u_drill | {u_drill=CTc/u_drill} | 7 | {work_mem=7MB} | f"
	case strings.HasPrefix(query, "CREATE ROLE"), strings.HasPrefix(query, "DROP ROLE"),
		strings.HasPrefix(query, "ALTER DATABASE"), strings.HasPrefix(query, "REVOKE"),
		strings.HasPrefix(query, "CREATE TABLE"), strings.HasPrefix(query, "ALTER TABLE"),
		strings.HasPrefix(query, "SELECT count(pg_terminate_backend"):
	case strings.HasPrefix(query, "INSERT INTO "+drillTable):
		value := query[strings.Index(query, "('")+2 : strings.Index(query, "')")]
		f.dbs[database] = append(f.dbs[database], drillRow{value, f.clock})
		f.all[database] = append(f.all[database], drillRow{value, f.clock})
	case strings.Contains(query, "clock_timestamp()"):
		f.target = f.clock.Truncate(time.Second)
		return f.target.Format(time.RFC3339), nil
	case query == "SELECT pg_current_xact_id()", strings.Contains(query, "pg_switch_wal"), strings.Contains(query, "last_archived_wal"):
		return "000000010000000000000009", nil
	case strings.Contains(query, "FROM pg_tables"):
		return "1", nil
	case strings.HasPrefix(query, "SELECT string_agg(v"):
		var values []string
		for _, r := range f.dbs[database] {
			values = append(values, r.value)
		}
		sort.Strings(values)
		return strings.Join(values, ","), nil
	default:
		return "", errors.New("unexpected query: " + query)
	}
	return "", nil
}

func (f *drillFake) Copy(_ context.Context, _, from, _, to string) error {
	var rows []drillRow
	for _, r := range f.all[from] {
		if f.ignoreTarget || !r.at.After(f.target) {
			rows = append(rows, r)
		}
	}
	f.dbs[to] = rows
	return nil
}

func (f *drillFake) options() DatabaseDrillOptions {
	return DatabaseDrillOptions{
		Timeout: time.Second, Poll: time.Millisecond, RunID: "20261204t064000z",
		Sleep: func(_ context.Context, d time.Duration) error {
			f.clock = f.clock.Add(d)
			return nil
		},
		Now: func() time.Time { return f.clock },
	}
}

func TestDatabaseDrillProvesARestoreToATimeOnlyTouchesItsDatabase(t *testing.T) {
	f := newDrillFake()

	report, err := DrillDatabase(context.Background(), f, f.options())
	if err != nil {
		t.Fatalf("drill failed: %v", err)
	}
	if report.Rows != "before" || report.Others != "db_customer1 db_customer2" {
		t.Errorf("report = %+v", report)
	}
	if _, ok := f.dbs["db_drill20261204t064000z"]; ok {
		t.Error("the drill's database is still there")
	}
}

// A restore that brought the database back to its latest state instead of the target
// time must fail the drill.
func TestDatabaseDrillFailsWhenTheRestoreIgnoresTheTargetTime(t *testing.T) {
	f := newDrillFake()
	f.ignoreTarget = true

	_, err := DrillDatabase(context.Background(), f, f.options())
	if !errors.Is(err, ErrDataMismatch) {
		t.Fatalf("err = %v, want ErrDataMismatch", err)
	}
	if _, ok := f.dbs["db_drill20261204t064000z"]; ok {
		t.Error("the drill's database is still there after a failed drill")
	}
}

// A restore that put the rows back but left the database open to PUBLIC, owned by the
// superuser or without its limit must fail the drill too.
func TestDatabaseDrillFailsWhenTheRestoredDatabaseLosesItsGrants(t *testing.T) {
	f := newDrillFake()
	f.skipTakeOver = true

	_, err := DrillDatabase(context.Background(), f, f.options())
	if !errors.Is(err, ErrDataMismatch) || !strings.Contains(err.Error(), "u_drill") {
		t.Fatalf("err = %v, want ErrDataMismatch naming the shape that was lost", err)
	}
}
