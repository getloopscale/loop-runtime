// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Restoring one customer database. Many customers share a cluster, so the cluster itself
// cannot go back in time for one of them: a temporary cluster is recovered from the
// backups at the requested moment, and the database is copied out of it, pod to pod,
// into a new database beside the running one. The new database is born closed to
// everyone but the superuser; once the copy is whole it takes the running database's
// owner, grants, connection limit and settings, and the two swap names. The customer
// loses connections only during the swap, and a restore that fails before it leaves the
// running database as it was. The cluster's roles are not in the copy, so the customer
// keeps the password and the blocked state it has now.

var (
	// ErrInvalidDatabase: the name is not a customer database's.
	ErrInvalidDatabase = errors.New("not a customer database name")
	// ErrNoDatabase: the database is not in the cluster, now or at the target time.
	ErrNoDatabase = errors.New("database not found")
	// ErrOutsideWindow: no completed base backup ended before the target time.
	ErrOutsideWindow = errors.New("target time outside the backup window")
	// ErrInterruptedSwap: an earlier restore stopped between the two renames, and the
	// database the customer had is under its replaced name. An operator decides which
	// one to keep.
	ErrInterruptedSwap = errors.New("an earlier restore stopped during the swap")
)

// customerDatabase is the shape loopdatabases gives a database's name. The name is
// spliced into SQL, so nothing else is accepted.
var customerDatabase = regexp.MustCompile(`^db_[a-z0-9]{1,40}$`)

// RestoringName is the database the copy is written into; ReplacedName is the name the
// running database takes during the swap, until it is dropped. Neither has the shape of
// a customer database's name, so no customer database can be one of them.
func RestoringName(database string) string { return database + "_restoring" }

// ReplacedName: see RestoringName.
func ReplacedName(database string) string { return database + "_replaced" }

// DatabasePlatform is a Platform that can also copy a database from one pod to another.
type DatabasePlatform interface {
	Platform
	// BackupBefore reports whether a completed base backup of the cluster ended at or
	// before t: recovery to t starts from one.
	BackupBefore(ctx context.Context, t time.Time) (bool, error)
	// Copy streams the objects and data of database `from` on pod fromPod into the
	// existing database `to` on toPod, stopping at the first error. Nothing is written
	// to the local disk.
	Copy(ctx context.Context, fromPod, from, toPod, to string) error
}

// DatabaseOptions bound one restore.
type DatabaseOptions struct {
	Database string
	Target   time.Time
	Timeout  time.Duration
	Poll     time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// DatabaseReport is what one restore did.
type DatabaseReport struct {
	Cluster      string        `json:"cluster"`
	Database     string        `json:"database"`
	Target       time.Time     `json:"target_time"`
	RecoveryTime time.Duration `json:"recovery_time_ns"`
	// SwapTime is how long the customer could not connect: from closing the running
	// database to the restored one taking its name.
	SwapTime     time.Duration `json:"swap_time_ns"`
	TablesBefore string        `json:"tables_before"`
	TablesAfter  string        `json:"tables_after"`
	// RolledBack is set when the swap failed and the running database got its name back.
	RolledBack bool `json:"rolled_back"`
}

// RestoreClusterName is the temporary cluster's name for a source cluster. The role that
// reads the backups trusts this name (infra-live identity/core-tenant-postgres).
func RestoreClusterName(source string) string { return source + "-restore" }

// RestoreDatabase puts one database back as it was at opts.Target. The temporary cluster
// and the restoring database are removed on every path that created them.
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
	if n, err := countDatabase(ctx, p, src.Primary, ReplacedName(opts.Database)); err != nil {
		return report, err
	} else if n != "0" {
		return report, fmt.Errorf("%w: %s holds what %s was; rename it back or drop it before restoring again",
			ErrInterruptedSwap, ReplacedName(opts.Database), opts.Database)
	}
	if err := hasDatabase(ctx, p, src.Primary, opts.Database); err != nil {
		return report, fmt.Errorf("%w on %s", err, src.Name)
	}

	if err := archivePastTarget(ctx, p, src.Primary, opts); err != nil {
		return report, err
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
	dropRestoring := "DROP DATABASE IF EXISTS " + RestoringName(opts.Database) + " WITH (FORCE)"
	if _, err := p.SQL(cleanupCtx, src.Primary, markerDB, dropRestoring); err != nil {
		restoreErr = errors.Join(restoreErr, fmt.Errorf("drop %s: %w", RestoringName(opts.Database), err))
	}
	if err := p.Delete(cleanupCtx, restore); err != nil {
		restoreErr = errors.Join(restoreErr, fmt.Errorf("remove %s: %w", restore, err))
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
	var err error
	if report.TablesBefore, err = tableCount(ctx, p, src.Primary, opts.Database); err != nil {
		return err
	}

	db, restoring, replaced := opts.Database, RestoringName(opts.Database), ReplacedName(opts.Database)
	for _, q := range createClosedSQL(restoring) {
		if _, err := p.SQL(ctx, src.Primary, markerDB, q); err != nil {
			return fmt.Errorf("create %s: %w", restoring, err)
		}
	}
	if err := sameLocale(ctx, p, src.Primary, db, restoring); err != nil {
		return err
	}
	if err := p.Copy(ctx, pod, db, src.Primary, restoring); err != nil {
		return fmt.Errorf("copy %s from %s: %w", db, restore, err)
	}
	if _, err := p.SQL(ctx, src.Primary, markerDB, takeOverSQL(db, restoring)); err != nil {
		return fmt.Errorf("give %s the owner, grants and settings of %s: %w", restoring, db, err)
	}
	if report.TablesAfter, err = tableCount(ctx, p, src.Primary, restoring); err != nil {
		return err
	}

	swapStart := time.Now()
	err = swap(ctx, p, src.Primary, db, restoring, replaced, report)
	report.SwapTime = time.Since(swapStart)
	if err != nil {
		return err
	}
	if _, err := p.SQL(ctx, src.Primary, markerDB, "DROP DATABASE "+replaced+" WITH (FORCE)"); err != nil {
		return fmt.Errorf("the restore is in place, but dropping %s failed: %w", replaced, err)
	}
	return nil
}

// createClosedSQL makes the database the copy goes into. CREATE DATABASE grants CONNECT
// and TEMPORARY to PUBLIC whatever the template says, so it is created refusing every
// connection, owned by the superuser, and PUBLIC's grant is taken away before anyone
// may connect: no customer of the cluster ever reads the restored data from it.
func createClosedSQL(restoring string) []string {
	return []string{
		"DROP DATABASE IF EXISTS " + restoring + " WITH (FORCE)",
		"CREATE DATABASE " + restoring + " WITH TEMPLATE template0 OWNER postgres ALLOW_CONNECTIONS false",
		"REVOKE ALL ON DATABASE " + restoring + " FROM PUBLIC",
		"ALTER DATABASE " + restoring + " WITH ALLOW_CONNECTIONS true",
	}
}

// sameLocale refuses a copy into a database whose encoding or collation differ from the
// running one's: template0 carries the cluster's defaults, and a database created with
// others would sort and compare differently once restored.
func sameLocale(ctx context.Context, p Platform, pod, db, restoring string) error {
	q := "SELECT count(DISTINCT (encoding, datcollate, datctype, datlocprovider, coalesce(datlocale, ''))) FROM pg_database WHERE datname IN ('" + db + "', '" + restoring + "')"
	n, err := p.SQL(ctx, pod, markerDB, q)
	if err != nil {
		return fmt.Errorf("compare the locales of %s and %s: %w", db, restoring, err)
	}
	if n != "1" {
		return fmt.Errorf("%s and %s differ in encoding or collation; the restore would change how the data sorts", db, restoring)
	}
	return nil
}

// takeOverSQL gives the restoring database what the running one has at the database
// level and the copy does not carry: its owner, its grants (none for PUBLIC unless the
// running one has them), its connection limit and its settings, per database and per
// role in the database.
func takeOverSQL(db, restoring string) string {
	return `DO $restore$
DECLARE
  src oid := (SELECT oid FROM pg_database WHERE datname = '` + db + `');
  r record;
BEGIN
  EXECUTE format('ALTER DATABASE %I OWNER TO %I', '` + restoring + `',
    (SELECT pg_get_userbyid(datdba) FROM pg_database WHERE oid = src));
  EXECUTE format('ALTER DATABASE %I WITH CONNECTION LIMIT %s', '` + restoring + `',
    (SELECT datconnlimit FROM pg_database WHERE oid = src));
  EXECUTE format('REVOKE ALL ON DATABASE %I FROM PUBLIC', '` + restoring + `');
  IF (SELECT datacl IS NULL FROM pg_database WHERE oid = src) THEN
    EXECUTE format('GRANT CONNECT, TEMPORARY ON DATABASE %I TO PUBLIC', '` + restoring + `');
  END IF;
  FOR r IN SELECT a.privilege_type, a.grantee
             FROM pg_database d, aclexplode(d.datacl) a WHERE d.oid = src LOOP
    EXECUTE format('GRANT %s ON DATABASE %I TO %s', r.privilege_type, '` + restoring + `',
      CASE WHEN r.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(r.grantee)) END);
  END LOOP;
  FOR r IN SELECT s.setrole, c.setting
             FROM pg_db_role_setting s, unnest(s.setconfig) c(setting) WHERE s.setdatabase = src LOOP
    IF r.setrole = 0 THEN
      EXECUTE format('ALTER DATABASE %I SET %I = %L', '` + restoring + `',
        split_part(r.setting, '=', 1), substr(r.setting, strpos(r.setting, '=') + 1));
    ELSE
      EXECUTE format('ALTER ROLE %I IN DATABASE %I SET %I = %L', pg_get_userbyid(r.setrole), '` + restoring + `',
        split_part(r.setting, '=', 1), substr(r.setting, strpos(r.setting, '=') + 1));
    END IF;
  END LOOP;
END
$restore$`
}

// swap closes the running database, ends its sessions and gives its name to the
// restoring one. When the second rename fails, the running database gets its name back
// and opens again.
func swap(ctx context.Context, p Platform, pod, db, restoring, replaced string, report *DatabaseReport) error {
	closeDB := "ALTER DATABASE " + db + " WITH ALLOW_CONNECTIONS false"
	terminate := "SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE datname = '" + db + "' AND pid <> pg_backend_pid()"
	if _, err := p.SQL(ctx, pod, markerDB, closeDB); err != nil {
		return fmt.Errorf("close %s: %w", db, err)
	}
	reopen := func(cause error) error {
		if _, err := p.SQL(ctx, pod, markerDB, "ALTER DATABASE "+db+" WITH ALLOW_CONNECTIONS true"); err != nil {
			return errors.Join(cause, fmt.Errorf("reopen %s: %w", db, err))
		}
		return cause
	}
	var renameErr error
	for range 5 {
		if _, err := p.SQL(ctx, pod, markerDB, terminate); err != nil {
			return reopen(fmt.Errorf("end the sessions of %s: %w", db, err))
		}
		if _, renameErr = p.SQL(ctx, pod, markerDB, "ALTER DATABASE "+db+" RENAME TO "+replaced); renameErr == nil {
			break
		}
	}
	if renameErr != nil {
		return reopen(fmt.Errorf("rename %s to %s: %w", db, replaced, renameErr))
	}
	if _, err := p.SQL(ctx, pod, markerDB, "ALTER DATABASE "+restoring+" RENAME TO "+db); err != nil {
		swapErr := fmt.Errorf("rename %s to %s: %w", restoring, db, err)
		if _, backErr := p.SQL(ctx, pod, markerDB, "ALTER DATABASE "+replaced+" RENAME TO "+db); backErr != nil {
			return errors.Join(swapErr, fmt.Errorf("%w: give %s its name back: %v", ErrInterruptedSwap, replaced, backErr))
		}
		report.RolledBack = true
		return reopen(swapErr)
	}
	return nil
}

func countDatabase(ctx context.Context, p Platform, pod, database string) (string, error) {
	n, err := p.SQL(ctx, pod, markerDB, "SELECT count(*) FROM pg_database WHERE datname = '"+database+"'")
	if err != nil {
		return "", fmt.Errorf("look for %s on %s: %w", database, pod, err)
	}
	return n, nil
}

func hasDatabase(ctx context.Context, p Platform, pod, database string) error {
	n, err := countDatabase(ctx, p, pod, database)
	if err != nil {
		return err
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

// archivePastTarget makes the archive reach past the target time. Recovery to a time stops at
// the first commit after it and replays only archived WAL, so a database nobody wrote to since
// the target, or a target a minute old, would end its recovery short of the target. One
// transaction with an id commits now, after the target; the switch closes its segment, and the
// restore waits until the archiver has it.
func archivePastTarget(ctx context.Context, p DatabasePlatform, primary string, opts DatabaseOptions) error {
	if _, err := p.SQL(ctx, primary, markerDB, "SELECT pg_current_xact_id()"); err != nil {
		return fmt.Errorf("commit after the target on %s: %w", primary, err)
	}
	segment, err := p.SQL(ctx, primary, markerDB, "SELECT pg_walfile_name(pg_switch_wal())")
	if err != nil {
		return fmt.Errorf("switch WAL on %s: %w", primary, err)
	}
	return waitArchived(ctx, p, primary, segment, Options{Timeout: opts.Timeout, Poll: opts.Poll})
}
