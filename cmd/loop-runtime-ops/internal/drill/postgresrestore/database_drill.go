// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// The database drill proves RestoreDatabase on a cluster of customer databases: it makes a
// database of its own, shaped like a customer's (owned by a role that may not log in, as a
// blocked customer's, closed to PUBLIC, with a connection limit and a setting), writes a
// row, takes the time, writes a second row, restores the database to that time and checks
// that the first row came back without the second, that the database kept its owner,
// grants, limit and setting, that the role still may not log in, and that no other
// database on the cluster changed. It removes its database and role at the end.

const drillTable = "loop_runtime_restore_drill"

// DatabaseDrillOptions bound the drill.
type DatabaseDrillOptions struct {
	Timeout time.Duration
	Poll    time.Duration
	// RunID names the drill's database, db_drill<RunID>, and its role, u_drill<RunID>:
	// lowercase letters and digits,
	// derived from the clock by the caller.
	RunID string
	// Sleep waits between the writes, so that each lands in another second than the
	// target time. Nil is a real sleep.
	Sleep func(context.Context, time.Duration) error
	// Now is the clock the restore checks the target against; nil is time.Now.
	Now func() time.Time
}

// DatabaseDrillReport is what one drill observed.
type DatabaseDrillReport struct {
	Restore DatabaseReport `json:"restore"`
	// Rows is what the drill's table held after the restore: "before" alone.
	Rows string `json:"rows"`
	// Others lists the cluster's other customer databases, the same before and after.
	Others string `json:"other_databases"`
	// Shape is the database's owner, grants, connection limit and settings, and whether
	// its role may log in: the same before and after.
	Shape string `json:"shape"`
}

// DrillDatabase runs the database drill. Its database is dropped on every path that
// created it.
func DrillDatabase(ctx context.Context, p DatabasePlatform, opts DatabaseDrillOptions) (DatabaseDrillReport, error) {
	var report DatabaseDrillReport
	sleep := opts.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	db := "db_drill" + opts.RunID
	if !customerDatabase.MatchString(db) {
		return report, fmt.Errorf("%w: %q", ErrInvalidDatabase, db)
	}
	src, err := p.Source(ctx)
	if err != nil {
		return report, fmt.Errorf("read the source cluster: %w", err)
	}
	wait := Options{Timeout: opts.Timeout, Poll: opts.Poll}
	err = poll(ctx, wait, func() (bool, error) { return p.HasCompletedBackup(ctx) })
	if errors.Is(err, errPollTimeout) {
		return report, fmt.Errorf("%w for cluster %s after %s", ErrNoBackup, src.Name, opts.Timeout)
	}
	if err != nil {
		return report, fmt.Errorf("list the backups of %s: %w", src.Name, err)
	}

	othersQuery := "SELECT coalesce(string_agg(datname, ' ' ORDER BY datname), '') FROM pg_database WHERE datname LIKE 'db\\_%' AND datname <> '" + db + "'"
	if report.Others, err = p.SQL(ctx, src.Primary, markerDB, othersQuery); err != nil {
		return report, fmt.Errorf("list the databases on %s: %w", src.Primary, err)
	}
	role := "u_drill" + opts.RunID
	drop := []string{"DROP DATABASE IF EXISTS " + db + " WITH (FORCE)", "DROP ROLE IF EXISTS " + role}
	for _, q := range drop {
		if _, err := p.SQL(ctx, src.Primary, markerDB, q); err != nil {
			return report, fmt.Errorf("remove a leftover %s: %w", db, err)
		}
	}
	for _, q := range []string{
		"CREATE ROLE " + role + " NOLOGIN",
		"CREATE DATABASE " + db + " OWNER " + role,
		"REVOKE ALL ON DATABASE " + db + " FROM PUBLIC",
		"ALTER DATABASE " + db + " WITH CONNECTION LIMIT 7",
		"ALTER DATABASE " + db + " SET work_mem = '7MB'",
	} {
		if _, err := p.SQL(ctx, src.Primary, markerDB, q); err != nil {
			return report, fmt.Errorf("create %s: %w", db, err)
		}
	}

	drillErr := drillDatabase(ctx, p, src, db, role, othersQuery, opts, sleep, &report)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	for _, q := range drop {
		if _, err := p.SQL(cleanupCtx, src.Primary, markerDB, q); err != nil {
			drillErr = errors.Join(drillErr, fmt.Errorf("drop %s: %w", db, err))
		}
	}
	return report, drillErr
}

// shapeQuery reads what a restore must not change about a database: its owner, grants,
// connection limit and settings, and whether its owner may log in.
func shapeQuery(db string) string {
	return "SELECT concat_ws(' | ', pg_get_userbyid(d.datdba), d.datacl::text, d.datconnlimit, " +
		"(SELECT s.setconfig::text FROM pg_db_role_setting s WHERE s.setdatabase = d.oid AND s.setrole = 0), " +
		"(SELECT r.rolcanlogin FROM pg_roles r WHERE r.oid = d.datdba)) FROM pg_database d WHERE d.datname = '" + db + "'"
}

func drillDatabase(ctx context.Context, p DatabasePlatform, src Source, db, role, othersQuery string, opts DatabaseDrillOptions, sleep func(context.Context, time.Duration) error, report *DatabaseDrillReport) error {
	var err error
	if report.Shape, err = p.SQL(ctx, src.Primary, markerDB, shapeQuery(db)); err != nil {
		return fmt.Errorf("read the shape of %s: %w", db, err)
	}
	for _, q := range []string{
		"CREATE TABLE " + drillTable + " (v text NOT NULL)",
		"ALTER TABLE " + drillTable + " OWNER TO " + role,
		"INSERT INTO " + drillTable + " VALUES ('before')",
	} {
		if _, err := p.SQL(ctx, src.Primary, db, q); err != nil {
			return fmt.Errorf("write to %s: %w", db, err)
		}
	}
	// PostgreSQL's clock, whole seconds: the target falls a second or more after the first
	// commit, and the second commit a second or more after the target.
	if err := sleep(ctx, 1500*time.Millisecond); err != nil {
		return err
	}
	raw, err := p.SQL(ctx, src.Primary, markerDB,
		`SELECT to_char(date_trunc('second', clock_timestamp() AT TIME ZONE 'UTC'), 'YYYY-MM-DD"T"HH24:MI:SS"Z"')`)
	if err != nil {
		return fmt.Errorf("read the clock of %s: %w", src.Primary, err)
	}
	target, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return fmt.Errorf("read the clock of %s: %q: %w", src.Primary, raw, err)
	}
	if err := sleep(ctx, 1500*time.Millisecond); err != nil {
		return err
	}
	if _, err := p.SQL(ctx, src.Primary, db, "INSERT INTO "+drillTable+" VALUES ('after')"); err != nil {
		return fmt.Errorf("write to %s: %w", db, err)
	}
	// Recovery to a time stops at the first commit after it, which has to be archived.
	segment, err := p.SQL(ctx, src.Primary, markerDB, "SELECT pg_walfile_name(pg_switch_wal())")
	if err != nil {
		return fmt.Errorf("switch WAL on %s: %w", src.Primary, err)
	}
	if err := waitArchived(ctx, p, src.Primary, segment, Options{Timeout: opts.Timeout, Poll: opts.Poll}); err != nil {
		return err
	}

	report.Restore, err = RestoreDatabase(ctx, p, DatabaseOptions{
		Database: db, Target: target, Timeout: opts.Timeout, Poll: opts.Poll, Now: opts.Now,
	})
	if err != nil {
		return err
	}
	if report.Rows, err = p.SQL(ctx, src.Primary, db, "SELECT string_agg(v, ',' ORDER BY v) FROM "+drillTable); err != nil {
		return fmt.Errorf("read %s after the restore: %w", db, err)
	}
	if report.Rows != "before" {
		return fmt.Errorf("%w: %s holds %q after the restore to %s, want only the row written before it",
			ErrDataMismatch, db, report.Rows, target.Format(time.RFC3339))
	}
	shape, err := p.SQL(ctx, src.Primary, markerDB, shapeQuery(db))
	if err != nil {
		return fmt.Errorf("read the shape of %s after the restore: %w", db, err)
	}
	if shape != report.Shape {
		return fmt.Errorf("%w: %s was %q and is %q after the restore", ErrDataMismatch, db, report.Shape, shape)
	}
	others, err := p.SQL(ctx, src.Primary, markerDB, othersQuery)
	if err != nil {
		return fmt.Errorf("list the databases on %s: %w", src.Primary, err)
	}
	if others != report.Others {
		return fmt.Errorf("%w: the other databases were %q and are %q after the restore", ErrDataMismatch, report.Others, others)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
