// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/tenantprovisioning"
)

// PostgresTenantProvisioningStore writes the tenants the console creates
// (tenantprovisioning.Route). Like PostgresBootstrapStore it runs on the cross-tenant pool:
// the tenant does not exist yet, so no tenant scope can be set, and tenants, tenant_members
// and subscriptions are under fail-closed RLS (migration 000062). Provision runs in the
// placement transaction the context carries, so the cell pick and every write commit
// together under the placement lock.
type PostgresTenantProvisioningStore struct {
	DB db.DBTX
}

var _ tenantprovisioning.Store = (*PostgresTenantProvisioningStore)(nil)

// ownerTeamQuery is the team a user's requests run in, in the order the console picks it
// (loop-console internal/auth/tenant.go membershipQuery): the team the user switched to,
// else the oldest membership.
const ownerTeamQuery = `SELECT t.id, t.slug, COALESCE(t.account_id, ''), t.cell_id, tm.role
	FROM tenants t JOIN tenant_members tm ON t.id = tm.tenant_id
	LEFT JOIN users u ON u.id = tm.user_id
	WHERE tm.user_id = $1
	ORDER BY (tm.tenant_id = u.active_tenant_id) IS TRUE DESC, tm.created_at ASC, tm.tenant_id ASC
	LIMIT 1`

// Provision resolves the request to a tenant on cellID, the cell the placement engine
// picked. In order: a tenant id that already exists is answered as it is (a retry), a
// signup whose owner already has a team gets that team, a team past the account's limit is
// refused, and otherwise the tenant, its owner membership and, when asked, the account's
// subscription are written. Only a written tenant takes cellID.
func (s *PostgresTenantProvisioningStore) Provision(ctx context.Context, cellID string, req tenantprovisioning.Request) (tenantprovisioning.Tenant, error) {
	conn := s.DB
	if tx := dbtx.TxFromContext(ctx); tx != nil {
		conn = tx
	}
	if conn == nil {
		return tenantprovisioning.Tenant{}, errors.New("tenant provisioning store: no database configured")
	}

	if existing, found, err := existingTenant(ctx, conn, req); err != nil || found {
		return existing, err
	}
	if req.FirstTeamOfOwner {
		var team tenantprovisioning.Tenant
		err := conn.QueryRow(ctx, ownerTeamQuery, req.OwnerID).
			Scan(&team.TenantID, &team.Slug, &team.AccountID, &team.CellID, &team.Role)
		if err == nil {
			return team, nil
		}
		if !errors.Is(err, db.ErrNoRows) {
			return tenantprovisioning.Tenant{}, fmt.Errorf("tenant provisioning store: read the team of %s: %w", req.OwnerID, err)
		}
	}
	if req.AccountTenantLimit != nil {
		var current int
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM tenants WHERE account_id = $1`, req.AccountID).Scan(&current); err != nil {
			return tenantprovisioning.Tenant{}, fmt.Errorf("tenant provisioning store: count the tenants of %s: %w", req.AccountID, err)
		}
		if current >= *req.AccountTenantLimit {
			return tenantprovisioning.Tenant{}, &tenantprovisioning.LimitError{Limit: *req.AccountTenantLimit, Current: current}
		}
	}

	slug, err := insertTenant(ctx, conn, cellID, req)
	if err != nil {
		return tenantprovisioning.Tenant{}, err
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO tenant_members (tenant_id, user_id, role, created_at, updated_at)
		 VALUES ($1, $2, 'owner', now(), now())
		 ON CONFLICT (tenant_id, user_id) DO NOTHING`,
		req.TenantID, req.OwnerID); err != nil {
		return tenantprovisioning.Tenant{}, fmt.Errorf("tenant provisioning store: owner membership of %s: %w", req.TenantID, err)
	}
	if req.SubscriptionPlan != "" {
		subscriptionID, err := newSubscriptionID()
		if err != nil {
			return tenantprovisioning.Tenant{}, err
		}
		// One subscription per account (UNIQUE account_id): an account that has one keeps it.
		if _, err := conn.Exec(ctx,
			`INSERT INTO subscriptions (id, tenant_id, account_id, plan, status, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, 'active', now(), now())
			 ON CONFLICT (account_id) DO NOTHING`,
			subscriptionID, req.TenantID, req.AccountID, req.SubscriptionPlan); err != nil {
			return tenantprovisioning.Tenant{}, fmt.Errorf("tenant provisioning store: subscription of %s: %w", req.AccountID, err)
		}
	}
	return tenantprovisioning.Tenant{
		TenantID: req.TenantID, Slug: slug, AccountID: req.AccountID, CellID: cellID, Role: "owner", Created: true,
	}, nil
}

// existingTenant answers a tenant id that already exists: the owner's own tenant as it is,
// another owner's as ErrTenantIDTaken.
func existingTenant(ctx context.Context, conn db.DBTX, req tenantprovisioning.Request) (tenantprovisioning.Tenant, bool, error) {
	var t tenantprovisioning.Tenant
	var ownerID string
	err := conn.QueryRow(ctx,
		`SELECT t.id, t.slug, COALESCE(t.account_id, ''), t.cell_id, t.owner_id, COALESCE(tm.role, '')
		   FROM tenants t
		   LEFT JOIN tenant_members tm ON tm.tenant_id = t.id AND tm.user_id = t.owner_id
		  WHERE t.id = $1`, req.TenantID).
		Scan(&t.TenantID, &t.Slug, &t.AccountID, &t.CellID, &ownerID, &t.Role)
	if errors.Is(err, db.ErrNoRows) {
		return tenantprovisioning.Tenant{}, false, nil
	}
	if err != nil {
		return tenantprovisioning.Tenant{}, false, fmt.Errorf("tenant provisioning store: read tenant %s: %w", req.TenantID, err)
	}
	if ownerID != req.OwnerID {
		return tenantprovisioning.Tenant{}, false, tenantprovisioning.ErrTenantIDTaken
	}
	return t, true, nil
}

// insertTenant writes the tenant on cellID and returns the slug it got. The slug is unique
// across tenants; a taken one gets the tenant id's first 8 random characters appended, the
// rule the console's signup and team creation used. The tenant id was checked above, under
// the placement lock, so a conflict here is the slug's.
func insertTenant(ctx context.Context, conn db.DBTX, cellID string, req tenantprovisioning.Request) (string, error) {
	const insert = `INSERT INTO tenants (id, display_name, slug, owner_id, account_id, cell_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, now(), now())
		ON CONFLICT DO NOTHING`
	slug := req.Slug
	for _, candidate := range []string{slug, suffixedSlug(slug, req.TenantID)} {
		res, err := conn.Exec(ctx, insert, req.TenantID, req.DisplayName, candidate, req.OwnerID, req.AccountID, cellID)
		if err != nil {
			return "", fmt.Errorf("tenant provisioning store: insert tenant %s: %w", req.TenantID, err)
		}
		if res.RowsAffected == 1 {
			return candidate, nil
		}
	}
	return "", tenantprovisioning.ErrSlugTaken
}

func suffixedSlug(slug, tenantID string) string {
	random := strings.TrimPrefix(tenantID, "tn-")
	if len(random) > 8 {
		random = random[:8]
	}
	return slug + "-" + random
}

// newSubscriptionID is a sub_<24 hex> id, the form the console's signup used.
func newSubscriptionID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("tenant provisioning store: subscription id: %w", err)
	}
	return "sub_" + hex.EncodeToString(b), nil
}
