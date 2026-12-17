// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package gitearestore

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// forge is a fake Platform: a running Gitea whose repositories are a map, a backup that
// copies it, and a scratch copy that holds what was restored.
type forge struct {
	calls    []string
	running  map[string]string
	backup   map[string]string
	dump     string
	scratch  map[string]string
	database string

	liveFindings, scratchFindings []string
	damaged                       []string
	loseMarker                    bool
	fail                          string // the call that fails
}

var errBroken = errors.New("broken")

func newForge() *forge { return &forge{running: map[string]string{"acme/app": "code"}} }

func (f *forge) call(name string) error {
	f.calls = append(f.calls, name)
	if f.fail == name {
		return errBroken
	}
	return nil
}

func (f *forge) CreateMarker(_ context.Context, repo, content string) error {
	f.running[repo] = content
	return f.call("create")
}

func (f *forge) DeleteMarker(_ context.Context, repo string) error {
	delete(f.running, repo)
	return f.call("delete")
}

func (f *forge) Findings(_ context.Context, where Instance) ([]string, error) {
	if where == Scratch {
		return f.scratchFindings, f.call("findings scratch")
	}
	return f.liveFindings, f.call("findings running")
}

func (f *forge) Backup(_ context.Context, _ string, _ time.Duration) error {
	f.backup = maps.Clone(f.running)
	return f.call("backup")
}

func (f *forge) WaitSnapshotData(context.Context, time.Time, time.Duration) error {
	return f.call("snapshot data")
}

func (f *forge) DumpDatabase(context.Context, time.Duration) ([]byte, error) {
	return []byte("dump"), f.call("dump")
}

func (f *forge) RestoreVolume(_ context.Context, _ string, _ time.Duration) error {
	f.scratch = maps.Clone(f.backup)
	if f.loseMarker {
		for repo := range f.scratch {
			if strings.Contains(repo, "restore-drill") {
				f.scratch[repo] = "something else"
			}
		}
	}
	return f.call("restore")
}

func (f *forge) StartScratch(context.Context, time.Duration) error { return f.call("start") }

func (f *forge) LoadDatabase(_ context.Context, dump []byte) error {
	f.database = string(dump)
	return f.call("load")
}

func (f *forge) CheckObjects(context.Context) (int, []string, error) {
	return len(f.scratch), f.damaged, f.call("fsck")
}

func (f *forge) ReadMarker(_ context.Context, repo string) (string, error) {
	return f.scratch[repo], f.call("read")
}

func (f *forge) Cleanup(context.Context, string) error { return f.call("cleanup") }

func run(t *testing.T, f *forge) (Report, error) {
	t.Helper()
	return Run(context.Background(), f, Options{
		RunID: "20261217t060000", Owner: "admin", Timeout: time.Minute,
		Now: func() time.Time { return time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC) },
	})
}

func TestADeletedRepositoryComesBackFromTheBackup(t *testing.T) {
	f := newForge()
	report, err := run(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if !report.MarkerRecovered || report.Repositories != 2 {
		t.Errorf("report %+v", report)
	}
	if !reflect.DeepEqual(f.running, map[string]string{"acme/app": "code"}) {
		t.Errorf("the running Gitea was left with %v", f.running)
	}
	if f.database != "dump" {
		t.Errorf("the scratch database holds %q", f.database)
	}
	// Deleting the marker before both halves are copied proves nothing, and restoring
	// before it is deleted does not prove that the backup is what brought it back.
	want := []string{"cleanup", "create", "findings running", "backup", "snapshot data", "dump", "delete", "restore"}
	if got := f.calls[:len(want)]; !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
	if last := f.calls[len(f.calls)-1]; last != "cleanup" {
		t.Errorf("the drill ended with %q, not its cleanup", last)
	}
}

func TestTheDrillFailsWhen(t *testing.T) {
	cases := map[string]struct {
		forge *forge
		want  error
	}{
		"the marker comes back with other content": {&forge{loseMarker: true}, ErrMarkerMismatch},
		"a restored repository is damaged":         {&forge{damaged: []string{"acme/app.git: missing blob"}}, ErrDamaged},
		"the copy has a finding the running one does not have": {&forge{
			liveFindings: []string{"[W] old"}, scratchFindings: []string{"[W] old", "[C] HEADs are broken for 1/2 repos"},
		}, ErrInconsistent},
		"the backup fails": {&forge{fail: "backup"}, errBroken},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.forge.running = map[string]string{}
			report, err := run(t, tc.forge)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %v", err, tc.want)
			}
			if report.MarkerRecovered {
				t.Error("the report says the marker came back")
			}
			if len(tc.forge.running) != 0 {
				t.Errorf("the marker stays on the running Gitea: %v", tc.forge.running)
			}
			if last := tc.forge.calls[len(tc.forge.calls)-1]; last != "cleanup" {
				t.Errorf("the drill ended with %q, not its cleanup", last)
			}
		})
	}
}

func TestAFindingTheRunningGiteaHasTooIsNotTheRestores(t *testing.T) {
	f := newForge()
	f.liveFindings = []string{"[W] Default branch for acme/empty doesn't point to a valid commit"}
	f.scratchFindings = f.liveFindings
	if _, err := run(t, f); err != nil {
		t.Fatal(err)
	}
}

func TestACleanupThatFailsFailsTheDrill(t *testing.T) {
	f := newForge()
	f.fail = "cleanup"
	if _, err := run(t, f); !errors.Is(err, errBroken) {
		t.Fatalf("error %v", err)
	}
}

// `gitea doctor check` exits 0 whatever it finds, and when it cannot open the database.
func TestDoctorsOutputIsJudgedByItsLines(t *testing.T) {
	found, err := parseDoctor("\n[1] Check Database Version\n - [I] Expected database version: 299\nOK\n\n" +
		"[2] Synchronize repo HEADs\n - [W] Default branch for a/b doesn't point to a valid commit\n" +
		" - [C] Default branches are broken for 1/2 repos\nOK\n\nAll done (checks: 2).\n")
	// The number of repositories is no finding: one made during the drill changes it.
	want := []string{"[W] Default branch for a/b doesn't point to a valid commit", "[C] Default branches are broken for 1 repos"}
	if err != nil || !slices.Equal(found, want) {
		t.Errorf("findings %q, %v", found, err)
	}
	if _, err := parseDoctor("[E] Error whilst initializing the database: connection refused\n"); err == nil {
		t.Error("a doctor that stopped early passed")
	}
	if found, err := parseDoctor("\n[1] Check Database Version\nERROR\n\nAll done (checks: 1).\n"); err != nil || len(found) != 1 {
		t.Errorf("a failed check gave %q, %v", found, err)
	}
}

func TestTheBackupTakesWhatTheScheduleTakes(t *testing.T) {
	out, err := backupManifest([]byte(`{"spec":{"schedule":"0 2 * * *","template":{"ttl":"336h","snapshotVolumes":true,
		"labelSelector":{"matchLabels":{"app":"gitea"}}}}}`), "gitea-restore-drill", "velero-system")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"kind":"Backup"`, `"app":"gitea"`, `"snapshotVolumes":true`, `"ttl":"1h0m0s"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("no %s in %s", want, out)
		}
	}
	// A backup with no volume snapshot completes too, and holds not one git object.
	if _, err := backupManifest([]byte(`{"spec":{"template":{"snapshotVolumes":false}}}`), "x", "y"); err == nil {
		t.Error("a schedule without volume snapshots passed")
	}
}

// The running Gitea's app.ini names the running database: the scratch one never reads it.
func TestTheScratchGiteaReachesOnlyItsOwnDatabase(t *testing.T) {
	if !strings.Contains(scratchConfig, "HOST = 127.0.0.1:5432") || strings.Contains(scratchConfig, "/data/gitea/conf") {
		t.Errorf("scratch config:\n%s", scratchConfig)
	}
	if strings.Contains(string(scratchManifest("gitea:1", "postgres:1", "claim")), "secretKeyRef") {
		t.Error("the scratch pod takes a credential")
	}
}

// PostgreSQL 16.16 keeps an attribute option, pg_attver, that pg_dump 16.10 writes into its
// dump and a 16.10 server refuses on restore, so the nightly drill failed on staging. pg_dump
// supports older servers only.
func TestAPgDumpOlderThanTheServerIsRefused(t *testing.T) {
	for _, c := range []struct {
		client, server string
		ok             bool
	}{
		{"pg_dump (PostgreSQL) 16.10", "160016", false},
		{"pg_dump (PostgreSQL) 16.16", "160016", true},
		{"pg_dump (PostgreSQL) 16.17", "160016", true},
		{"pg_dump (PostgreSQL) 17.2", "160016", true},
		{"pg_dump (PostgreSQL) 15.14", "160016", false},
		{"pg_dump (PostgreSQL) 16.16 (Debian 16.16-1.pgdg13+1)", "160016", true},
		{"no version here", "160016", false},
		{"pg_dump (PostgreSQL) 16.16", "not a number", false},
	} {
		err := checkDumpable(c.client, c.server)
		if (err == nil) != c.ok {
			t.Errorf("checkDumpable(%q, %q) = %v, want ok %v", c.client, c.server, err, c.ok)
		}
	}
	err := checkDumpable("pg_dump (PostgreSQL) 16.10", "160016")
	if err == nil || !strings.Contains(err.Error(), "16.10") || !strings.Contains(err.Error(), "16.16") {
		t.Errorf("the refusal names neither version: %v", err)
	}
}

// A node keeps the image it pulled first under a tag, so a run would dump with whatever
// minor of the major was newest when the node first ran the drill.
func TestTheDrillsPostgresContainersPullTheirImageEachRun(t *testing.T) {
	dump, err := dumpManifest("HOST = db:5432\nNAME = gitea\n", []byte(`{"spec":{"template":{"spec":{"initContainers":[{"env":[
		{"name":"GITEA__database__USER","value":"gitea"},{"name":"GITEA__database__PASSWD","value":"x"}]}]}}}}`), "postgres:16-alpine")
	if err != nil {
		t.Fatal(err)
	}
	for name, manifest := range map[string][]byte{"dump": dump, "scratch": scratchManifest("gitea:1", "postgres:16-alpine", "claim")} {
		if !strings.Contains(string(manifest), `"image":"postgres:16-alpine","imagePullPolicy":"Always"`) {
			t.Errorf("the %s pod's postgres container does not pull its image each run:\n%s", name, manifest)
		}
	}
}
