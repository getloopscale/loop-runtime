// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbconv"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresTenantDeletionQueue is the store the tenant deletion worker drives (migration
// 000129, #874). It runs on the cross-tenant pool of the worker, which must be a pgx pool:
// the purge is one transaction.
type PostgresTenantDeletionQueue struct {
	DB db.DBTX
}

// ClaimDue takes up to batch due tenant deletions no worker holds, moves them to deleting,
// holds them for lease under a new token, and counts the attempt.
func (q *PostgresTenantDeletionQueue) ClaimDue(ctx context.Context, batch int32, lease time.Duration) ([]ports.TenantDeletionClaim, error) {
	rows, err := generated.New().ClaimDueTenantDeletions(ctx, db.Generated(q.DB), generated.ClaimDueTenantDeletionsParams{
		LeaseSeconds: lease.Seconds(), Batch: batch,
	})
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: claim the due deletions: %w", err)
	}
	out := make([]ports.TenantDeletionClaim, 0, len(rows))
	for _, r := range rows {
		c := ports.TenantDeletionClaim{
			TenantID: r.TenantID, RequestedBy: r.RequestedBy, Reason: r.Reason, Force: r.Force,
			Attempts: int(r.AttemptCount), StartedAt: r.StartedAt.Time, LeaseToken: pgtypeUUIDToString(r.LeaseToken),
		}
		if r.RequestedByUserID != nil {
			c.RequestedByUserID = *r.RequestedByUserID
		}
		out = append(out, c)
	}
	return out, nil
}

// SetStep records the step the deletion is at. ports.ErrTenantDeletionLeaseLost when another
// worker holds it.
func (q *PostgresTenantDeletionQueue) SetStep(ctx context.Context, c ports.TenantDeletionClaim, step string) error {
	token, err := leaseTokenUUID(c)
	if err != nil {
		return err
	}
	n, err := generated.New().SetTenantDeletionStep(ctx, db.Generated(q.DB), generated.SetTenantDeletionStepParams{
		Step: step, TenantID: c.TenantID, LeaseToken: token,
	})
	if err != nil {
		return fmt.Errorf("tenant deletion queue: record step %s of %s: %w", step, c.TenantID, err)
	}
	if n == 0 {
		return fmt.Errorf("tenant deletion queue: record step %s of %s: %w", step, c.TenantID, ports.ErrTenantDeletionLeaseLost)
	}
	return nil
}

// Defer ends the attempt: records why the deletion is not done, when to look again, and
// releases the lease. ports.ErrTenantDeletionLeaseLost when another worker holds it.
func (q *PostgresTenantDeletionQueue) Defer(ctx context.Context, c ports.TenantDeletionClaim, next time.Time, b ports.TenantDeletionBlocker) error {
	token, err := leaseTokenUUID(c)
	if err != nil {
		return err
	}
	n, err := generated.New().DeferTenantDeletion(ctx, db.Generated(q.DB), generated.DeferTenantDeletionParams{
		LastError: &b.Message, LastErrorCode: &b.Code, LastErrorKind: &b.Kind,
		NextAttemptAt: dbconv.TimeToTimestamptz(next), TenantID: c.TenantID, LeaseToken: token,
	})
	if err != nil {
		return fmt.Errorf("tenant deletion queue: defer %s: %w", c.TenantID, err)
	}
	if n == 0 {
		return fmt.Errorf("tenant deletion queue: defer %s: %w", c.TenantID, ports.ErrTenantDeletionLeaseLost)
	}
	return nil
}

// ListProjects returns the projects the tenant still has.
func (q *PostgresTenantDeletionQueue) ListProjects(ctx context.Context, tenantID string) ([]ports.TenantProjectRef, error) {
	rows, err := generated.New().ListTenantProjectsForDeletion(ctx, db.Generated(q.DB), tenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: list the projects of %s: %w", tenantID, err)
	}
	out := make([]ports.TenantProjectRef, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.TenantProjectRef{ID: r.ID, Name: r.Name})
	}
	return out, nil
}

// Purge removes what is left of the tenant in the database and writes its tombstone, in one
// transaction that first locks the claimed row under the worker's token: a worker whose
// lease was taken over gets ports.ErrTenantDeletionLeaseLost and changes nothing, so a tenant
// is purged once. The tenant's delete cascades to its pending row.
func (q *PostgresTenantDeletionQueue) Purge(ctx context.Context, c ports.TenantDeletionClaim) (ports.TenantPurgeCounts, error) {
	token, err := leaseTokenUUID(c)
	if err != nil {
		return nil, err
	}
	adapter, ok := q.DB.(*db.PgxAdapter)
	if !ok || adapter.Pool == nil {
		return nil, fmt.Errorf("tenant deletion queue: the purge needs a pgx pool to run atomically, got DBTX %T", q.DB)
	}
	pgtx, err := adapter.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: begin the purge of %s: %w", c.TenantID, err)
	}
	defer func() { _ = pgtx.Rollback(ctx) }() // no-op after a successful Commit
	tx := db.Generated(&db.PgxTxAdapter{Tx: pgtx})
	gen := generated.New()

	if _, err := gen.LockClaimedTenantDeletion(ctx, tx, generated.LockClaimedTenantDeletionParams{
		TenantID: c.TenantID, LeaseToken: token,
	}); errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("tenant deletion queue: purge %s: %w", c.TenantID, ports.ErrTenantDeletionLeaseLost)
	} else if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: lock the deletion of %s: %w", c.TenantID, err)
	}
	// The tenant's row, locked as the cascade locks it: a project created after the worker
	// last looked holds a key share lock on it, so it is either committed and counted here,
	// or waits for this transaction and then fails.
	if _, err := gen.AdminLockTenantsForEviction(ctx, tx, []string{c.TenantID}); err != nil {
		return nil, fmt.Errorf("tenant deletion queue: lock the tenant %s: %w", c.TenantID, err)
	}
	if n, err := gen.CountTenantProjects(ctx, tx, c.TenantID); err != nil {
		return nil, fmt.Errorf("tenant deletion queue: count the projects of %s: %w", c.TenantID, err)
	} else if n > 0 {
		return nil, fmt.Errorf("tenant deletion queue: purge %s: %d projects: %w", c.TenantID, n, ports.ErrTenantStillHasProjects)
	}
	slug, err := gen.GetTenantSlug(ctx, tx, c.TenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: read the slug of %s: %w", c.TenantID, err)
	}
	counts := ports.TenantPurgeCounts{}
	if n, err := gen.CountTenantCustomDomains(ctx, tx, c.TenantID); err != nil {
		return nil, fmt.Errorf("tenant deletion queue: count the custom domains of %s: %w", c.TenantID, err)
	} else if n > 0 {
		return nil, fmt.Errorf("tenant deletion queue: purge %s: %d custom domains: %w", c.TenantID, n, ports.ErrTenantStillHasDomains)
	}
	// Usage the Account's subscription can still bill waits for the console's reporter, which
	// finds a record's subscription through its team (#2002); usage nothing can bill any more
	// goes with the team and is counted in its tombstone.
	if n, err := gen.CountBillableUnreportedUsage(ctx, tx, c.TenantID); err != nil {
		return nil, fmt.Errorf("tenant deletion queue: read the unreported usage of %s: %w", c.TenantID, err)
	} else if n > 0 {
		return nil, fmt.Errorf("tenant deletion queue: purge %s: %d usage records: %w", c.TenantID, n, ports.ErrTenantHasUnreportedUsage)
	}
	unbilled, err := gen.CountUnreportedUsage(ctx, tx, c.TenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: count the unreported usage of %s: %w", c.TenantID, err)
	}
	counts["usage_records_unbilled"] = unbilled
	moved, err := gen.MoveAccountSubscriptionOffTenant(ctx, tx, c.TenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: move the Account's subscription off %s: %w", c.TenantID, err)
	}
	counts["subscriptions_moved"] = moved
	if n, err := gen.CountLiveStripeSubscriptionsOfTenant(ctx, tx, c.TenantID); err != nil {
		return nil, fmt.Errorf("tenant deletion queue: read the subscription of %s: %w", c.TenantID, err)
	} else if n.Live > n.Ending {
		return nil, fmt.Errorf("tenant deletion queue: purge %s: %w", c.TenantID, ports.ErrTenantHoldsLiveSubscription)
	} else if n.Ending > 0 {
		return nil, fmt.Errorf("tenant deletion queue: purge %s: %w", c.TenantID, ports.ErrTenantSubscriptionEnding)
	}
	usage, err := gen.PurgeTenantUsageRecords(ctx, tx, c.TenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: remove the usage records of %s: %w", c.TenantID, err)
	}
	counts["usage_records"] = usage
	evicted, err := NewTenantStoreSqlc(q.DB).evictInTx(ctx, tx, []string{c.TenantID})
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: purge %s: %w", c.TenantID, err)
	}
	if evicted.Tenants != 1 {
		return nil, fmt.Errorf("tenant deletion queue: purge %s removed %d tenant rows, want 1", c.TenantID, evicted.Tenants)
	}
	for table, n := range map[string]int64{
		"source_archives": evicted.SourceArchives, "environment_targets": evicted.EnvironmentTargets,
		"releases": evicted.Releases, "builds": evicted.Builds, "projects": evicted.Projects,
		"subscriptions": evicted.Subscriptions, "tenant_members": evicted.TenantMembers,
		"tenants": evicted.Tenants, "metering_cursor": evicted.MeteringCursors,
	} {
		counts[table] = n
	}
	cleaned, err := json.Marshal(counts)
	if err != nil {
		return nil, fmt.Errorf("tenant deletion queue: encode what the purge of %s removed: %w", c.TenantID, err)
	}
	if _, err := gen.InsertTenantTombstone(ctx, tx, generated.InsertTenantTombstoneParams{
		TenantID: c.TenantID, TenantSlug: slug, RequestedBy: c.RequestedBy, Reason: c.Reason, ResourcesCleaned: cleaned,
		RequestedByUserID: dbconv.StringEmptyToNilPtr(c.RequestedByUserID),
	}); err != nil {
		return nil, fmt.Errorf("tenant deletion queue: write the tombstone of %s: %w", c.TenantID, err)
	}
	if err := pgtx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("tenant deletion queue: commit the purge of %s: %w", c.TenantID, err)
	}
	return counts, nil
}

func leaseTokenUUID(c ports.TenantDeletionClaim) (pgtype.UUID, error) {
	var u pgtype.UUID
	if err := u.Scan(c.LeaseToken); err != nil {
		return u, fmt.Errorf("tenant deletion queue: lease token %q of %s is not a UUID: %w", c.LeaseToken, c.TenantID, err)
	}
	return u, nil
}
