// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
// restore brings back the rows committed by the target time. brokenRestore makes the
// restore bring everything back, as a recovery that ignored the target would.
type drillFake struct {
	source Source
	clock  time.Time
	dbs    map[string][]drillRow
	// all keeps every row ever committed, as the archive does.
	all     map[string][]drillRow
	target  time.Time
	dumps   map[string]time.Time
	dir     string
	broken  bool
	dropped []string
}

func newDrillFake(t *testing.T) *drillFake {
	return &drillFake{
		source: newDatabaseFake().source,
		clock:  time.Date(2026, 12, 4, 6, 40, 0, 200_000_000, time.UTC),
		dbs:    map[string][]drillRow{"db_customer1": nil, "db_customer2": nil},
		all:    map[string][]drillRow{},
		dumps:  map[string]time.Time{},
		dir:    t.TempDir(),
	}
}

func (f *drillFake) Source(context.Context) (Source, error)           { return f.source, nil }
func (f *drillFake) HasCompletedBackup(context.Context) (bool, error) { return true, nil }
func (f *drillFake) BackupBefore(context.Context, time.Time) (bool, error) {
	return true, nil
}
func (f *drillFake) Apply(_ context.Context, manifest []byte) error {
	return nil
}
func (f *drillFake) Phase(context.Context, string) (string, error) { return healthyPhase, nil }
func (f *drillFake) Delete(context.Context, string) error          { return nil }

func (f *drillFake) SQL(_ context.Context, pod, database, query string) (string, error) {
	switch {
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
	case strings.HasPrefix(query, "DROP DATABASE IF EXISTS "):
		name := strings.Fields(query)[4]
		if _, ok := f.dbs[name]; ok {
			f.dropped = append(f.dropped, name)
		}
		delete(f.dbs, name)
	case strings.HasPrefix(query, "CREATE DATABASE "):
		f.dbs[strings.Fields(query)[2]] = nil
	case strings.HasPrefix(query, "CREATE TABLE"):
	case strings.HasPrefix(query, "INSERT INTO "+drillTable):
		value := query[strings.Index(query, "('")+2 : strings.Index(query, "')")]
		f.dbs[database] = append(f.dbs[database], drillRow{value, f.clock})
		f.all[database] = append(f.all[database], drillRow{value, f.clock})
	case strings.Contains(query, "clock_timestamp()"):
		f.target = f.clock.Truncate(time.Second)
		return f.target.Format(time.RFC3339), nil
	case strings.Contains(query, "pg_switch_wal"), strings.Contains(query, "last_archived_wal"):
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

func (f *drillFake) Dump(_ context.Context, pod, database, path string) error {
	if err := os.WriteFile(path, []byte("dump"), 0o600); err != nil {
		return err
	}
	f.dumps[path] = f.clock
	return nil
}

func (f *drillFake) Restore(_ context.Context, _ string, path string) error {
	db := strings.SplitN(filepath.Base(path), "-", 2)[0]
	var rows []drillRow
	for _, r := range f.all[db] {
		if f.broken || !r.at.After(f.target) || strings.HasSuffix(path, "-before.dump") {
			rows = append(rows, r)
		}
	}
	f.dbs[db] = rows
	return nil
}

func (f *drillFake) options() DatabaseDrillOptions {
	return DatabaseDrillOptions{
		Dir: f.dir, Timeout: time.Second, Poll: time.Millisecond, RunID: "20261204t064000z",
		Sleep: func(_ context.Context, d time.Duration) error {
			f.clock = f.clock.Add(d)
			return nil
		},
		Now: func() time.Time { return f.clock },
	}
}

func TestDatabaseDrillProvesARestoreToATimeOnlyTouchesItsDatabase(t *testing.T) {
	f := newDrillFake(t)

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
	for _, dump := range []string{report.Restore.BeforeDump, report.Restore.RestoredDump} {
		if _, err := os.Stat(dump); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("dump %s was left behind", dump)
		}
	}
}

// A restore that brought the database back to its latest state instead of the target
// time must fail the drill.
func TestDatabaseDrillFailsWhenTheRestoreIgnoresTheTargetTime(t *testing.T) {
	f := newDrillFake(t)
	f.broken = true

	_, err := DrillDatabase(context.Background(), f, f.options())
	if !errors.Is(err, ErrDataMismatch) {
		t.Fatalf("err = %v, want ErrDataMismatch", err)
	}
	if _, ok := f.dbs["db_drill20261204t064000z"]; ok {
		t.Error("the drill's database is still there after a failed drill")
	}
}
