// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package pgrestore is the recovered cluster's side of deliveryrestore.Begin: where the
// recovery's replay ended, and the call of delivery_begin_restore (migration 000104).
package pgrestore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/deliveryrestore"
	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/deliveryrestore/boundobject"
)

// Database implements deliveryrestore.Database on a connection to the primary of the
// recovered cluster, as the schema's owner (a superuser, which pg_read_file needs).
type Database struct {
	Conn *pgx.Conn
}

var _ deliveryrestore.Database = Database{}

// ReplayEnd is where the recovery's replay ended: the switch point of the timeline the
// promotion opened, read from its history file. pg_last_wal_replay_lsn() would not do: it
// names no timeline, and it is NULL once a cluster starts without recovery.
func (d Database) ReplayEnd(ctx context.Context) (deliveryrestore.Position, error) {
	var inRecovery bool
	var walFile string
	if err := d.Conn.QueryRow(ctx, `SELECT pg_is_in_recovery(), COALESCE(pg_walfile_name(pg_current_wal_lsn()), '')`).Scan(&inRecovery, &walFile); err != nil {
		// pg_current_wal_lsn() raises while in recovery; the same answer as inRecovery.
		return deliveryrestore.Position{}, fmt.Errorf("read the current timeline: %w", err)
	}
	if inRecovery {
		return deliveryrestore.Position{}, errors.New("the cluster is still in recovery: the replay has not ended")
	}
	timeline, err := walFileTimeline(walFile)
	if err != nil {
		return deliveryrestore.Position{}, err
	}
	if timeline < 2 {
		return deliveryrestore.Position{}, fmt.Errorf("the cluster is on timeline %d: no promotion ended a recovery", timeline)
	}
	var history string
	name := fmt.Sprintf("pg_wal/%08X.history", timeline)
	if err := d.Conn.QueryRow(ctx, `SELECT pg_read_file($1)`, name).Scan(&history); err != nil {
		return deliveryrestore.Position{}, fmt.Errorf("read %s: %w", name, err)
	}
	return parseHistory(history, timeline)
}

// walFileTimeline reads the timeline of a WAL file name: its first 8 hexadecimal digits.
func walFileTimeline(name string) (uint32, error) {
	if len(name) != 24 {
		return 0, fmt.Errorf("WAL file name %q is not 24 hexadecimal digits", name)
	}
	tl, err := strconv.ParseUint(name[:8], 16, 32)
	if err != nil {
		return 0, fmt.Errorf("WAL file name %q: %w", name, err)
	}
	return uint32(tl), nil
}

// parseHistory reads a timeline history file. Each line is a parent timeline, the switch
// point where its child began, and a reason, tab-separated; comments start with #. The last
// line is where the current timeline began, so where the replay before it ended.
func parseHistory(history string, timeline uint32) (deliveryrestore.Position, error) {
	var last deliveryrestore.Position
	seen := false
	for i, line := range strings.Split(history, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return deliveryrestore.Position{}, fmt.Errorf("history of timeline %d, line %d: %q has no switch point", timeline, i+1, line)
		}
		parent, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil || parent < 1 {
			return deliveryrestore.Position{}, fmt.Errorf("history of timeline %d, line %d: parent timeline %q", timeline, i+1, fields[0])
		}
		lsn, err := boundobject.ParseLSN(strings.ToUpper(fields[1]))
		if err != nil || lsn == 0 {
			return deliveryrestore.Position{}, fmt.Errorf("history of timeline %d, line %d: switch point %q", timeline, i+1, fields[1])
		}
		if seen && (uint32(parent) <= last.Timeline || lsn < last.LSN) {
			return deliveryrestore.Position{}, fmt.Errorf("history of timeline %d, line %d: %s after %s does not move forward", timeline, i+1, line, last)
		}
		last, seen = deliveryrestore.Position{Timeline: uint32(parent), LSN: lsn}, true
	}
	if !seen {
		return deliveryrestore.Position{}, fmt.Errorf("the history of timeline %d names no switch point", timeline)
	}
	if last.Timeline >= timeline {
		return deliveryrestore.Position{}, fmt.Errorf("the history of timeline %d ends on timeline %d, not an older one", timeline, last.Timeline)
	}
	return last, nil
}

// BeginRestore calls delivery_begin_restore in a transaction of its own, under READ
// COMMITTED, which the function requires.
func (d Database) BeginRestore(ctx context.Context, generation int64, historyComplete bool) error {
	return pgx.BeginTxFunc(ctx, d.Conn, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT delivery_begin_restore($1, $2)`, generation, historyComplete)
		return err
	})
}

// NextGeneration is the restore generation after the newest one recorded: the first restore
// is 2, since every delivery row starts at generation 1.
func NextGeneration(ctx context.Context, conn *pgx.Conn) (int64, error) {
	var g int64
	if err := conn.QueryRow(ctx, `SELECT COALESCE(max(restore_generation), 1) + 1 FROM delivery_restores`).Scan(&g); err != nil {
		return 0, fmt.Errorf("read the newest restore generation: %w", err)
	}
	return g, nil
}
