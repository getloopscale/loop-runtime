// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package gitearestore proves that Gitea's repositories come back from a Velero backup. It
// makes a marker repository on the running Gitea, takes the backup the nightly schedule
// takes, deletes the marker, restores the volume from its snapshot into a namespace of its
// own, and reads the marker there. The running Gitea keeps serving, and keeps nothing.
//
// The volume snapshot is crash-consistent: Gitea writes while it is taken. So the copy is
// checked too, with git fsck on every repository and gitea doctor on the repositories
// against their database.
package gitearestore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// DatabaseHalf says how the drill's database copy differs from a production recovery.
const DatabaseHalf = "pg_dump taken right after the volume snapshot; production restores RDS to the time of the snapshot"

var (
	// ErrMarkerMismatch: the restored volume does not hold the marker as it was written.
	ErrMarkerMismatch = errors.New("restored marker differs")
	// ErrDamaged: git fsck found a restored repository with missing or corrupt objects.
	ErrDamaged = errors.New("restored repositories are damaged")
	// ErrInconsistent: gitea doctor finds something on the copy it does not on the original.
	ErrInconsistent = errors.New("restored repositories and database disagree")
)

// Instance is a Gitea the drill looks at.
type Instance int

const (
	// Running is the Gitea that serves.
	Running Instance = iota
	// Scratch is the copy restored from the backup.
	Scratch
)

// Platform is what the drill runs against.
type Platform interface {
	// CreateMarker makes a private repository with a file that holds content.
	CreateMarker(ctx context.Context, repo, content string) error
	// DeleteMarker deletes the repository; one that is not there is no error.
	DeleteMarker(ctx context.Context, repo string) error
	// Findings are the warnings and errors of gitea doctor.
	Findings(ctx context.Context, where Instance) ([]string, error)
	// Backup takes the backup of the nightly schedule, with its volume snapshot.
	Backup(ctx context.Context, name string, timeout time.Duration) error
	// WaitSnapshotData waits until a snapshot taken after since holds its data. EC2 fixes the
	// content when it creates the snapshot; the emulator copies the volume a moment later.
	WaitSnapshotData(ctx context.Context, since time.Time, timeout time.Duration) error
	DumpDatabase(ctx context.Context, timeout time.Duration) ([]byte, error)
	// RestoreVolume restores the claim of the backup into the scratch namespace.
	RestoreVolume(ctx context.Context, backup string, timeout time.Duration) error
	// StartScratch starts a pod with the restored volume and an empty database.
	StartScratch(ctx context.Context, timeout time.Duration) error
	LoadDatabase(ctx context.Context, dump []byte) error
	// CheckObjects runs git fsck on every restored repository.
	CheckObjects(ctx context.Context) (repositories int, damaged []string, err error)
	ReadMarker(ctx context.Context, repo string) (string, error)
	// Cleanup removes the scratch namespace, the backup and its snapshot.
	Cleanup(ctx context.Context, backup string) error
}

// Options bound the drill.
type Options struct {
	// RunID identifies the marker; it has to be valid in a repository name.
	RunID string
	// Owner is the account that owns the marker repository.
	Owner   string
	Timeout time.Duration
	Now     func() time.Time
}

// Report is what one drill observed.
type Report struct {
	Marker          string        `json:"marker"`
	BackupTime      time.Duration `json:"backup_time_ns"`
	RestoreTime     time.Duration `json:"restore_time_ns"`
	Repositories    int           `json:"repositories_checked"`
	DatabaseHalf    string        `json:"database_half"`
	MarkerRecovered bool          `json:"marker_recovered"`
}

// backupName is fixed: a run finds and removes what an interrupted one left.
const backupName = "gitea-restore-drill"

// Run executes the drill. What it creates is removed on every path.
func Run(ctx context.Context, p Platform, opts Options) (report Report, err error) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	repo := opts.Owner + "/restore-drill-" + opts.RunID
	report = Report{Marker: repo, DatabaseHalf: DatabaseHalf}

	if err := p.Cleanup(ctx, backupName); err != nil {
		return report, fmt.Errorf("remove what an earlier run left: %w", err)
	}
	markerStands := true
	defer func() {
		// The caller's context may be done; what the drill made still has to go.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if markerStands {
			if derr := p.DeleteMarker(cleanup, repo); derr != nil {
				err = errors.Join(err, fmt.Errorf("delete the marker repository %s: %w", repo, derr))
			}
		}
		if cerr := p.Cleanup(cleanup, backupName); cerr != nil {
			err = errors.Join(err, fmt.Errorf("remove the restored copy: %w", cerr))
		}
	}()

	if err := p.CreateMarker(ctx, repo, opts.RunID); err != nil {
		return report, fmt.Errorf("create the marker repository: %w", err)
	}
	before, err := p.Findings(ctx, Running)
	if err != nil {
		return report, fmt.Errorf("run gitea doctor on the running Gitea: %w", err)
	}

	start := now()
	if err := p.Backup(ctx, backupName, opts.Timeout); err != nil {
		return report, fmt.Errorf("take the backup: %w", err)
	}
	if err := p.WaitSnapshotData(ctx, start, opts.Timeout); err != nil {
		return report, fmt.Errorf("wait for the snapshot's data: %w", err)
	}
	dump, err := p.DumpDatabase(ctx, opts.Timeout)
	if err != nil {
		return report, fmt.Errorf("dump Gitea's database: %w", err)
	}
	report.BackupTime = now().Sub(start)
	if err := p.DeleteMarker(ctx, repo); err != nil {
		return report, fmt.Errorf("delete the marker repository: %w", err)
	}
	markerStands = false

	start = now()
	if err := p.RestoreVolume(ctx, backupName, opts.Timeout); err != nil {
		return report, fmt.Errorf("restore the volume: %w", err)
	}
	if err := p.StartScratch(ctx, opts.Timeout); err != nil {
		return report, fmt.Errorf("start the restored copy: %w", err)
	}
	if err := p.LoadDatabase(ctx, dump); err != nil {
		return report, fmt.Errorf("load the database of the copy: %w", err)
	}
	report.RestoreTime = now().Sub(start)

	repositories, damaged, err := p.CheckObjects(ctx)
	report.Repositories = repositories
	if err != nil {
		return report, fmt.Errorf("run git fsck on the copy: %w", err)
	}
	if len(damaged) > 0 {
		return report, fmt.Errorf("%w: %s", ErrDamaged, strings.Join(damaged, "; "))
	}
	after, err := p.Findings(ctx, Scratch)
	if err != nil {
		return report, fmt.Errorf("run gitea doctor on the copy: %w", err)
	}
	if found := slices.DeleteFunc(after, func(f string) bool { return slices.Contains(before, f) }); len(found) > 0 {
		return report, fmt.Errorf("%w: %s", ErrInconsistent, strings.Join(found, "; "))
	}
	got, err := p.ReadMarker(ctx, repo)
	if err != nil {
		return report, fmt.Errorf("read the marker from the copy: %w", err)
	}
	if got != opts.RunID {
		return report, fmt.Errorf("%w: got %q, want %q", ErrMarkerMismatch, got, opts.RunID)
	}
	report.MarkerRecovered = true
	return report, nil
}
