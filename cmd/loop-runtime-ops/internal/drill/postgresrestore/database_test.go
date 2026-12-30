// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	restoreNow    = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	restoreTarget = time.Date(2026, 12, 4, 10, 30, 0, 0, time.UTC)
)

// fakeDatabasePlatform is a cluster of customer databases. It records, in order, what was
// done to it, and keeps the names of the databases on the running cluster and on the
// recovered one, so a test can tell which database a step reached.
type fakeDatabasePlatform struct {
	source       Source
	backupBefore bool
	// databases on the running cluster and on the recovered one.
	running, recovered map[string]bool
	copyFails          bool
	// failRename makes the rename that gives the restoring database its name fail.
	failRename bool
	locales    string
	// archived is what pg_stat_archiver reports as the last archived WAL.
	archived string

	ops     []string
	applied []byte
}

func newDatabaseFake() *fakeDatabasePlatform {
	return &fakeDatabasePlatform{
		source: Source{
			Name: "tenant-postgres-1", Namespace: "loop-runtime-tenant-databases",
			Image:       "registry.example/postgresql:19.0",
			StorageSize: "5Gi",
			ObjectStore: "tenant-postgres-1", ServerName: "tenant-postgres-1",
			RoleARN: "arn:aws:iam::000000000000:role/loop-runtime-staging-core-tenant-postgres",
			Primary: "tenant-postgres-1-1",
		},
		backupBefore: true,
		running:      map[string]bool{"db_abc123": true},
		recovered:    map[string]bool{"db_abc123": true},
		locales:      "1",
		archived:     "000000010000000000000005",
	}
}

func (f *fakeDatabasePlatform) record(op string) { f.ops = append(f.ops, op) }

func (f *fakeDatabasePlatform) Source(context.Context) (Source, error) { return f.source, nil }

func (f *fakeDatabasePlatform) HasCompletedBackup(context.Context) (bool, error) { return true, nil }
func (f *fakeDatabasePlatform) LatestBackupStart(context.Context) (time.Time, error) {
	return time.Time{}, nil
}

func (f *fakeDatabasePlatform) BackupBefore(_ context.Context, t time.Time) (bool, error) {
	if !t.Equal(restoreTarget) {
		return false, errors.New("asked about a time other than the target")
	}
	return f.backupBefore, nil
}

func (f *fakeDatabasePlatform) dbs(pod string) map[string]bool {
	if strings.HasPrefix(pod, RestoreClusterName(f.source.Name)) {
		return f.recovered
	}
	return f.running
}

func (f *fakeDatabasePlatform) SQL(_ context.Context, pod, _ string, query string) (string, error) {
	f2 := strings.Fields(query)
	switch {
	case strings.HasPrefix(query, "DO $restore$"):
		f.record("take over on " + pod)
		return "", nil
	case query == "SELECT pg_current_xact_id()":
		f.record("commit on " + pod)
		return "771", nil
	case query == "SELECT pg_walfile_name(pg_switch_wal())":
		f.record("switch WAL on " + pod)
		return "000000010000000000000005", nil
	case query == "SELECT last_archived_wal FROM pg_stat_archiver":
		return f.archived, nil
	case strings.Contains(query, "FROM pg_database WHERE datname = '"):
		name := query[strings.Index(query, "= '")+3 : strings.LastIndex(query, "'")]
		if f.dbs(pod)[name] {
			return "1", nil
		}
		return "0", nil
	case strings.Contains(query, "FROM pg_tables"):
		return "3", nil
	case strings.Contains(query, "count(DISTINCT (encoding"):
		return f.locales, nil
	case strings.HasPrefix(query, "SELECT count(pg_terminate_backend"):
		f.record("end sessions on " + pod)
		return "0", nil
	case strings.HasPrefix(query, "DROP DATABASE"):
		name := f2[len(f2)-3]
		if f2[2] == "IF" {
			name = f2[4]
		}
		f.record("drop " + name)
		delete(f.running, name)
		return "", nil
	case strings.HasPrefix(query, "CREATE DATABASE"):
		f.record(query)
		f.running[f2[2]] = true
		return "", nil
	case strings.Contains(query, " RENAME TO "):
		from, to := f2[2], f2[5]
		if f.failRename && from == RestoringName("db_abc123") {
			f.record("rename " + from + " to " + to + " (refused)")
			return "", errors.New("ERROR: database is being accessed by other users")
		}
		f.record("rename " + from + " to " + to)
		delete(f.running, from)
		f.running[to] = true
		return "", nil
	case strings.HasPrefix(query, "ALTER DATABASE"), strings.HasPrefix(query, "REVOKE"):
		f.record(query)
		return "", nil
	}
	return "", errors.New("unexpected query: " + query)
}

func (f *fakeDatabasePlatform) Apply(_ context.Context, manifest []byte) error {
	f.record("apply")
	f.applied = manifest
	return nil
}

func (f *fakeDatabasePlatform) Phase(context.Context, string) (string, error) {
	return healthyPhase, nil
}

func (f *fakeDatabasePlatform) Delete(_ context.Context, cluster string) error {
	f.record("delete " + cluster)
	return nil
}

func (f *fakeDatabasePlatform) Copy(_ context.Context, fromPod, from, toPod, to string) error {
	f.record("copy " + from + " from " + fromPod + " into " + to + " on " + toPod)
	if f.copyFails {
		return errors.New("pg_restore: error: could not execute query")
	}
	return nil
}

func restoreOptions() DatabaseOptions {
	return DatabaseOptions{
		Database: "db_abc123", Target: restoreTarget,
		Timeout: time.Second, Poll: time.Millisecond,
		Now: func() time.Time { return restoreNow },
	}
}

func TestRestoreDatabaseCopiesIntoANewDatabaseAndSwapsTheNames(t *testing.T) {
	f := newDatabaseFake()

	report, err := RestoreDatabase(context.Background(), f, restoreOptions())
	if err != nil {
		t.Fatalf("restore failed: %v", err)
	}

	want := []string{
		"commit on tenant-postgres-1-1",
		"switch WAL on tenant-postgres-1-1",
		"delete tenant-postgres-1-restore",
		"apply",
		"drop db_abc123_restoring",
		"CREATE DATABASE db_abc123_restoring WITH TEMPLATE template0 OWNER postgres ALLOW_CONNECTIONS false",
		"REVOKE ALL ON DATABASE db_abc123_restoring FROM PUBLIC",
		"ALTER DATABASE db_abc123_restoring WITH ALLOW_CONNECTIONS true",
		"copy db_abc123 from tenant-postgres-1-restore-1 into db_abc123_restoring on tenant-postgres-1-1",
		"take over on tenant-postgres-1-1",
		"ALTER DATABASE db_abc123 WITH ALLOW_CONNECTIONS false",
		"end sessions on tenant-postgres-1-1",
		"rename db_abc123 to db_abc123_replaced",
		"rename db_abc123_restoring to db_abc123",
		"drop db_abc123_replaced",
		"drop db_abc123_restoring",
		"delete tenant-postgres-1-restore",
	}
	if strings.Join(f.ops, "\n") != strings.Join(want, "\n") {
		t.Errorf("operations:\n%s\nwant:\n%s", strings.Join(f.ops, "\n"), strings.Join(want, "\n"))
	}
	if report.RolledBack || report.TablesBefore != "3" || report.TablesAfter != "3" {
		t.Errorf("report = %+v", report)
	}
	if !f.running["db_abc123"] || f.running["db_abc123_replaced"] || f.running["db_abc123_restoring"] {
		t.Errorf("databases left on the cluster: %v", f.running)
	}
}

// Recovery to a time stops at the first commit after it, and only WAL in the archive can be
// replayed. A database nobody wrote to since the target time, or a target a minute ago, has no
// such commit archived yet: the restore writes one and waits for its segment before it
// recovers anything, so the recovery cannot end short of the target.
func TestRestoreDatabaseArchivesACommitAfterTheTargetBeforeRecovering(t *testing.T) {
	f := newDatabaseFake()
	if _, err := RestoreDatabase(context.Background(), f, restoreOptions()); err != nil {
		t.Fatalf("restore failed: %v", err)
	}
	commit := slices.Index(f.ops, "commit on tenant-postgres-1-1")
	switched := slices.Index(f.ops, "switch WAL on tenant-postgres-1-1")
	apply := slices.Index(f.ops, "apply")
	if commit < 0 || !(commit < switched && switched < apply) {
		t.Errorf("want commit < switch WAL < apply, got %d %d %d in %v", commit, switched, apply, f.ops)
	}
}

func TestRestoreDatabaseRecoversNothingUntilTheCommitIsArchived(t *testing.T) {
	f := newDatabaseFake()
	f.archived = "000000010000000000000004"

	_, err := RestoreDatabase(context.Background(), f, restoreOptions())
	if !errors.Is(err, ErrNotArchived) {
		t.Fatalf("err = %v, want ErrNotArchived", err)
	}
	if slices.Contains(f.ops, "apply") {
		t.Errorf("the restore recovered before the WAL was archived: %v", f.ops)
	}
}

// The restored data never sits in a database another role of the cluster may connect to:
// the restoring database refuses connections until PUBLIC's grant is gone, and the copy
// comes after.
func TestRestoreDatabaseCopiesOnlyIntoADatabaseClosedToPublic(t *testing.T) {
	f := newDatabaseFake()
	if _, err := RestoreDatabase(context.Background(), f, restoreOptions()); err != nil {
		t.Fatalf("restore failed: %v", err)
	}
	create := slices.IndexFunc(f.ops, func(op string) bool { return strings.HasPrefix(op, "CREATE DATABASE db_abc123_restoring") })
	revoke := slices.Index(f.ops, "REVOKE ALL ON DATABASE db_abc123_restoring FROM PUBLIC")
	open := slices.Index(f.ops, "ALTER DATABASE db_abc123_restoring WITH ALLOW_CONNECTIONS true")
	copied := slices.IndexFunc(f.ops, func(op string) bool { return strings.HasPrefix(op, "copy ") })
	if create < 0 || !strings.Contains(f.ops[create], "ALLOW_CONNECTIONS false") || !strings.Contains(f.ops[create], "OWNER postgres") {
		t.Fatalf("the restoring database is not created closed and owned by the superuser: %v", f.ops)
	}
	if !(create < revoke && revoke < open && open < copied) {
		t.Errorf("want create < revoke < open < copy, got %d %d %d %d in %v", create, revoke, open, copied, f.ops)
	}
}

// The temporary cluster recovers to the target time, under the name the backup role
// trusts, and archives nothing into the archive it reads.
func TestRestoreDatabaseRecoversATemporaryClusterToTheTargetTime(t *testing.T) {
	f := newDatabaseFake()
	if _, err := RestoreDatabase(context.Background(), f, restoreOptions()); err != nil {
		t.Fatalf("restore failed: %v", err)
	}

	var cluster map[string]any
	if err := yaml.Unmarshal(f.applied, &cluster); err != nil {
		t.Fatalf("decode the applied manifest: %v", err)
	}
	meta := cluster["metadata"].(map[string]any)
	if meta["name"] != "tenant-postgres-1-restore" || meta["namespace"] != "loop-runtime-tenant-databases" {
		t.Errorf("metadata = %v", meta)
	}
	spec := cluster["spec"].(map[string]any)
	recovery := spec["bootstrap"].(map[string]any)["recovery"].(map[string]any)
	target, _ := recovery["recoveryTarget"].(map[string]any)
	if target["targetTime"] != "2026-12-04T10:30:00Z" {
		t.Errorf("recoveryTarget = %v, want targetTime 2026-12-04T10:30:00Z", recovery["recoveryTarget"])
	}
	if _, ok := spec["plugins"]; ok {
		t.Error("the temporary cluster archives through the plugin")
	}
}

// A copy that fails leaves the customer's database as it was: never closed, never renamed.
func TestRestoreDatabaseLeavesTheRunningDatabaseAloneWhenTheCopyFails(t *testing.T) {
	f := newDatabaseFake()
	f.copyFails = true

	_, err := RestoreDatabase(context.Background(), f, restoreOptions())
	if err == nil {
		t.Fatal("restore succeeded although the copy failed")
	}
	for _, op := range f.ops {
		if strings.HasPrefix(op, "rename") || strings.HasPrefix(op, "ALTER DATABASE db_abc123 ") || strings.HasPrefix(op, "end sessions") {
			t.Errorf("the failed restore touched the running database: %q", op)
		}
	}
	if !f.running["db_abc123"] || f.running["db_abc123_restoring"] {
		t.Errorf("databases left on the cluster: %v", f.running)
	}
	if f.ops[len(f.ops)-1] != "delete tenant-postgres-1-restore" {
		t.Errorf("the temporary cluster was not removed: %v", f.ops)
	}
}

// A database with another encoding or collation than the running one is not copied into.
func TestRestoreDatabaseRefusesACopyThatWouldChangeTheCollation(t *testing.T) {
	f := newDatabaseFake()
	f.locales = "2"

	_, err := RestoreDatabase(context.Background(), f, restoreOptions())
	if err == nil || !strings.Contains(err.Error(), "collation") {
		t.Fatalf("err = %v, want a refusal naming the collation", err)
	}
	if slices.ContainsFunc(f.ops, func(op string) bool { return strings.HasPrefix(op, "copy ") }) {
		t.Errorf("the restore copied into a database with another locale: %v", f.ops)
	}
}

// When the restored database cannot take the name, the running one gets it back and opens
// again: the customer is left with the database it had.
func TestRestoreDatabaseGivesTheNameBackWhenTheSwapFails(t *testing.T) {
	f := newDatabaseFake()
	f.failRename = true

	report, err := RestoreDatabase(context.Background(), f, restoreOptions())
	if err == nil {
		t.Fatal("restore succeeded although the swap failed")
	}
	if !report.RolledBack {
		t.Error("the report does not say the database got its name back")
	}
	want := []string{
		"rename db_abc123_restoring to db_abc123 (refused)",
		"rename db_abc123_replaced to db_abc123",
		"ALTER DATABASE db_abc123 WITH ALLOW_CONNECTIONS true",
		"drop db_abc123_restoring",
		"delete tenant-postgres-1-restore",
	}
	last := f.ops[len(f.ops)-len(want):]
	if strings.Join(last, "\n") != strings.Join(want, "\n") {
		t.Errorf("last operations:\n%s\nwant:\n%s", strings.Join(last, "\n"), strings.Join(want, "\n"))
	}
	if !f.running["db_abc123"] {
		t.Error("the database is gone after the failed swap")
	}
}

// A database created after the target time has no copy to restore: the running one is
// left alone.
func TestRestoreDatabaseLeavesTheDatabaseAloneWhenItDidNotExistAtTheTargetTime(t *testing.T) {
	f := newDatabaseFake()
	f.recovered = map[string]bool{}

	_, err := RestoreDatabase(context.Background(), f, restoreOptions())
	if !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("err = %v, want ErrNoDatabase", err)
	}
	for _, op := range f.ops {
		if strings.HasPrefix(op, "rename") || strings.HasPrefix(op, "copy") || strings.HasPrefix(op, "CREATE") {
			t.Errorf("the restore did %q", op)
		}
	}
	if f.ops[len(f.ops)-1] != "delete tenant-postgres-1-restore" {
		t.Errorf("the temporary cluster was not removed: %v", f.ops)
	}
}

// What is refused is refused before anything is created.
func TestRestoreDatabaseRefusesBeforeCreatingAnything(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*fakeDatabasePlatform, *DatabaseOptions)
		want error
	}{
		"a name that is not a customer database's": {func(_ *fakeDatabasePlatform, o *DatabaseOptions) { o.Database = "postgres" }, ErrInvalidDatabase},
		"a name with SQL in it":                    {func(_ *fakeDatabasePlatform, o *DatabaseOptions) { o.Database = "db_a'; DROP DATABASE x; --" }, ErrInvalidDatabase},
		"a target in the future":                   {func(_ *fakeDatabasePlatform, o *DatabaseOptions) { o.Target = restoreNow.Add(time.Minute) }, ErrOutsideWindow},
		"no base backup before the target":         {func(f *fakeDatabasePlatform, _ *DatabaseOptions) { f.backupBefore = false }, ErrOutsideWindow},
		"a database the cluster does not hold":     {func(f *fakeDatabasePlatform, _ *DatabaseOptions) { f.running = map[string]bool{} }, ErrNoDatabase},
		"an earlier restore stopped in its swap": {func(f *fakeDatabasePlatform, _ *DatabaseOptions) {
			f.running = map[string]bool{"db_abc123_replaced": true}
		}, ErrInterruptedSwap},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDatabaseFake()
			opts := restoreOptions()
			tc.edit(f, &opts)

			_, err := RestoreDatabase(context.Background(), f, opts)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(f.ops) != 0 {
				t.Errorf("the refused restore did %v", f.ops)
			}
		})
	}
}

func TestCompletedBackupBeforeReadsOnlyThisClustersCompletedBackups(t *testing.T) {
	lines := strings.Join([]string{
		"platform-postgres completed 2026-12-04T03:00:10Z",
		"tenant-postgres-1 failed 2026-12-04T03:00:10Z",
		"tenant-postgres-1 running ",
		"tenant-postgres-1 completed 2026-12-04T11:00:00Z",
	}, "\n")
	if completedBackupBefore(lines, "tenant-postgres-1", restoreTarget) {
		t.Error("a backup that stopped after the target counts as before it")
	}
	lines += "\ntenant-postgres-1 completed 2026-12-04T03:00:10Z"
	if !completedBackupBefore(lines, "tenant-postgres-1", restoreTarget) {
		t.Error("a completed backup that stopped before the target does not count")
	}
}
