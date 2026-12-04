// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"
)

// Restoring one customer database. Many customers share a cluster, so the cluster itself
// cannot go back in time for one of them: a temporary cluster is recovered from the
// backups at the requested moment, the database is copied out of it, and it replaces the
// running database. The cluster's roles are not in the copy, so the customer keeps the
// password and the blocked state it has now. The running database is dumped first, and
// put back if the restore fails.

var (
	// ErrInvalidDatabase: the name is not a customer database's.
	ErrInvalidDatabase = errors.New("not a customer database name")
	// ErrNoDatabase: the database is not in the cluster, now or at the target time.
	ErrNoDatabase = errors.New("database not found")
	// ErrOutsideWindow: no completed base backup ended before the target time.
	ErrOutsideWindow = errors.New("target time outside the backup window")
)

// customerDatabase is the shape loopdatabases gives a database's name. The name is
// spliced into SQL, so nothing else is accepted.
var customerDatabase = regexp.MustCompile(`^db_[a-z0-9]{1,40}$`)

// DatabasePlatform is a Platform that can also copy a database in and out of a pod.
type DatabasePlatform interface {
	Platform
	// BackupBefore reports whether a completed base backup of the cluster ended at or
	// before t: recovery to t starts from one.
	BackupBefore(ctx context.Context, t time.Time) (bool, error)
	// Dump writes the database, with its CREATE DATABASE and grants, to path.
	Dump(ctx context.Context, pod, database, path string) error
	// Restore creates the database a dump at path holds.
	Restore(ctx context.Context, pod, path string) error
}

// DatabaseOptions bound one restore.
type DatabaseOptions struct {
	Database string
	Target   time.Time
	// Dir keeps the two dumps: the database as it was, and as it is restored.
	Dir     string
	Timeout time.Duration
	Poll    time.Duration
	// RunID names the dumps. The caller derives it from the clock.
	RunID string
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// DatabaseReport is what one restore did.
type DatabaseReport struct {
	Cluster      string        `json:"cluster"`
	Database     string        `json:"database"`
	Target       time.Time     `json:"target_time"`
	RecoveryTime time.Duration `json:"recovery_time_ns"`
	// BeforeDump holds the database as it was when the restore began: restoring it puts
	// the database back.
	BeforeDump string `json:"before_dump"`
	// RestoredDump holds the database at the target time.
	RestoredDump string `json:"restored_dump"`
	TablesBefore string `json:"tables_before"`
	TablesAfter  string `json:"tables_after"`
	// RolledBack is set when the restore failed and the database was put back as it was.
	RolledBack bool `json:"rolled_back"`
}

// RestoreClusterName is the temporary cluster's name for a source cluster. The role that
// reads the backups trusts this name (infra-live identity/core-tenant-postgres).
func RestoreClusterName(source string) string { return source + "-restore" }

// RestoreDatabase puts one database back as it was at opts.Target. The temporary cluster is
// removed on every path that created it.
func RestoreDatabase(ctx context.Context, p DatabasePlatform, opts DatabaseOptions) (DatabaseReport, error) {
	report := DatabaseReport{Database: opts.Database, Target: opts.Target}
	if !customerDatabase.MatchString(opts.Database) {
		return report, fmt.Errorf("%w: %q", ErrInvalidDatabase, opts.Database)
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	if opts.Target.IsZero() || opts.Target.After(now()) {
		return report, fmt.Errorf("%w: %s is not in the past", ErrOutsideWindow, opts.Target.Format(time.RFC3339))
	}
	src, err := p.Source(ctx)
	if err != nil {
		return report, fmt.Errorf("read the source cluster: %w", err)
	}
	report.Cluster = src.Name

	ok, err := p.BackupBefore(ctx, opts.Target)
	if err != nil {
		return report, fmt.Errorf("list the backups of %s: %w", src.Name, err)
	}
	if !ok {
		return report, fmt.Errorf("%w: no completed backup of %s ended by %s", ErrOutsideWindow, src.Name, opts.Target.Format(time.RFC3339))
	}
	if err := hasDatabase(ctx, p, src.Primary, opts.Database); err != nil {
		return report, fmt.Errorf("%w on %s", err, src.Name)
	}

	restore := RestoreClusterName(src.Name)
	manifest, err := recoveryManifest(src, restore, opts.Target)
	if err != nil {
		return report, err
	}
	if err := p.Delete(ctx, restore); err != nil {
		return report, fmt.Errorf("remove a leftover %s: %w", restore, err)
	}
	start := time.Now()
	if err := p.Apply(ctx, manifest); err != nil {
		return report, fmt.Errorf("create %s: %w", restore, err)
	}
	restoreErr := replace(ctx, p, src, restore, opts, &report, start)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	if err := p.Delete(cleanupCtx, restore); err != nil {
		return report, errors.Join(restoreErr, fmt.Errorf("remove %s: %w", restore, err))
	}
	return report, restoreErr
}

func replace(ctx context.Context, p DatabasePlatform, src Source, restore string, opts DatabaseOptions, report *DatabaseReport, start time.Time) error {
	if err := waitHealthy(ctx, p, restore, Options{Timeout: opts.Timeout, Poll: opts.Poll}); err != nil {
		return err
	}
	report.RecoveryTime = time.Since(start)
	pod := restore + "-1"
	if err := hasDatabase(ctx, p, pod, opts.Database); err != nil {
		return fmt.Errorf("%w at %s", err, opts.Target.Format(time.RFC3339))
	}

	report.BeforeDump = filepath.Join(opts.Dir, opts.Database+"-"+opts.RunID+"-before.dump")
	report.RestoredDump = filepath.Join(opts.Dir, opts.Database+"-"+opts.RunID+"-restored.dump")
	var err error
	if report.TablesBefore, err = tableCount(ctx, p, src.Primary, opts.Database); err != nil {
		return err
	}
	if err := p.Dump(ctx, src.Primary, opts.Database, report.BeforeDump); err != nil {
		return fmt.Errorf("dump %s as it is: %w", opts.Database, err)
	}
	if err := p.Dump(ctx, pod, opts.Database, report.RestoredDump); err != nil {
		return fmt.Errorf("dump %s from %s: %w", opts.Database, restore, err)
	}

	drop := "DROP DATABASE IF EXISTS " + opts.Database + " WITH (FORCE)"
	if _, err := p.SQL(ctx, src.Primary, markerDB, drop); err != nil {
		return fmt.Errorf("drop %s: %w", opts.Database, err)
	}
	if err := p.Restore(ctx, src.Primary, report.RestoredDump); err != nil {
		restoreErr := fmt.Errorf("restore %s: %w", opts.Database, err)
		if _, dropErr := p.SQL(ctx, src.Primary, markerDB, drop); dropErr != nil {
			return errors.Join(restoreErr, fmt.Errorf("drop the partial %s: %w; it is still in %s", opts.Database, dropErr, report.BeforeDump))
		}
		if backErr := p.Restore(ctx, src.Primary, report.BeforeDump); backErr != nil {
			return errors.Join(restoreErr, fmt.Errorf("put %s back: %w; it is still in %s", opts.Database, backErr, report.BeforeDump))
		}
		report.RolledBack = true
		return restoreErr
	}
	report.TablesAfter, err = tableCount(ctx, p, src.Primary, opts.Database)
	return err
}

func hasDatabase(ctx context.Context, p Platform, pod, database string) error {
	n, err := p.SQL(ctx, pod, markerDB, "SELECT count(*) FROM pg_database WHERE datname = '"+database+"'")
	if err != nil {
		return fmt.Errorf("look for %s on %s: %w", database, pod, err)
	}
	if n != "1" {
		return fmt.Errorf("%w: %s", ErrNoDatabase, database)
	}
	return nil
}

func tableCount(ctx context.Context, p Platform, pod, database string) (string, error) {
	n, err := p.SQL(ctx, pod, database,
		"SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema')")
	if err != nil {
		return "", fmt.Errorf("count the tables of %s on %s: %w", database, pod, err)
	}
	return n, nil
}
