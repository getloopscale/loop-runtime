// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package postgresrestore

import (
	"context"
	"errors"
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
// done to it, so a test can tell a restore that dropped the database before copying it
// out from one that did not.
type fakeDatabasePlatform struct {
	source       Source
	backupBefore bool
	// databases on the running cluster and on the recovered one.
	running, recovered map[string]bool
	restoreFails       bool
	phase              string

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
		phase:        healthyPhase,
	}
}

func (f *fakeDatabasePlatform) record(op string) { f.ops = append(f.ops, op) }

func (f *fakeDatabasePlatform) Source(context.Context) (Source, error) { return f.source, nil }

func (f *fakeDatabasePlatform) HasCompletedBackup(context.Context) (bool, error) { return true, nil }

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
	switch {
	case strings.Contains(query, "FROM pg_database WHERE datname = '"):
		name := query[strings.Index(query, "= '")+3 : strings.LastIndex(query, "'")]
		if f.dbs(pod)[name] {
			return "1", nil
		}
		return "0", nil
	case strings.HasPrefix(query, "DROP DATABASE IF EXISTS "):
		name := strings.Fields(query)[4]
		f.record("drop " + name + " on " + pod)
		delete(f.running, name)
		return "", nil
	case strings.Contains(query, "FROM pg_tables"):
		return "3", nil
	}
	return "", errors.New("unexpected query: " + query)
}

func (f *fakeDatabasePlatform) Apply(_ context.Context, manifest []byte) error {
	f.record("apply")
	f.applied = manifest
	return nil
}

func (f *fakeDatabasePlatform) Phase(context.Context, string) (string, error) { return f.phase, nil }

func (f *fakeDatabasePlatform) Delete(_ context.Context, cluster string) error {
	f.record("delete " + cluster)
	return nil
}

func (f *fakeDatabasePlatform) Dump(_ context.Context, pod, database, path string) error {
	f.record("dump " + database + " from " + pod + " to " + path)
	return nil
}

func (f *fakeDatabasePlatform) Restore(_ context.Context, pod, path string) error {
	f.record("restore " + path + " on " + pod)
	if f.restoreFails && strings.HasSuffix(path, "-restored.dump") {
		return errors.New("pg_restore: error")
	}
	f.running["db_abc123"] = true
	return nil
}

func restoreOptions() DatabaseOptions {
	return DatabaseOptions{
		Database: "db_abc123", Target: restoreTarget, Dir: "/var/restores",
		Timeout: time.Second, Poll: time.Millisecond, RunID: "20261204T120000Z",
		Now: func() time.Time { return restoreNow },
	}
}

func TestRestoreDatabaseReplacesTheDatabaseWithItsCopyAtTheTargetTime(t *testing.T) {
	f := newDatabaseFake()

	report, err := RestoreDatabase(context.Background(), f, restoreOptions())
	if err != nil {
		t.Fatalf("restore failed: %v", err)
	}

	want := []string{
		"delete tenant-postgres-1-restore",
		"apply",
		"dump db_abc123 from tenant-postgres-1-1 to /var/restores/db_abc123-20261204T120000Z-before.dump",
		"dump db_abc123 from tenant-postgres-1-restore-1 to /var/restores/db_abc123-20261204T120000Z-restored.dump",
		"drop db_abc123 on tenant-postgres-1-1",
		"restore /var/restores/db_abc123-20261204T120000Z-restored.dump on tenant-postgres-1-1",
		"delete tenant-postgres-1-restore",
	}
	if strings.Join(f.ops, "\n") != strings.Join(want, "\n") {
		t.Errorf("operations:\n%s\nwant:\n%s", strings.Join(f.ops, "\n"), strings.Join(want, "\n"))
	}
	if report.BeforeDump != "/var/restores/db_abc123-20261204T120000Z-before.dump" || report.RolledBack {
		t.Errorf("report = %+v", report)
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

// A failed restore leaves the customer with the database as it was, not with none.
func TestRestoreDatabasePutsTheDatabaseBackWhenTheRestoreFails(t *testing.T) {
	f := newDatabaseFake()
	f.restoreFails = true

	report, err := RestoreDatabase(context.Background(), f, restoreOptions())
	if err == nil {
		t.Fatal("restore succeeded although pg_restore failed")
	}
	if !report.RolledBack {
		t.Error("the report does not say the database was put back")
	}
	last := f.ops[len(f.ops)-3:]
	want := []string{
		"drop db_abc123 on tenant-postgres-1-1",
		"restore /var/restores/db_abc123-20261204T120000Z-before.dump on tenant-postgres-1-1",
		"delete tenant-postgres-1-restore",
	}
	if strings.Join(last, "\n") != strings.Join(want, "\n") {
		t.Errorf("last operations:\n%s\nwant:\n%s", strings.Join(last, "\n"), strings.Join(want, "\n"))
	}
	if !f.running["db_abc123"] {
		t.Error("the database is gone after the failed restore")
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
		if strings.HasPrefix(op, "drop") || strings.HasPrefix(op, "dump") {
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
