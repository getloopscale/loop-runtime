// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// readDomain is what the verification handler and the auto-verify hold during the TXT lookup.
func readDomain(t *testing.T, super *pgxpool.Pool, name string) ports.CustomDomain {
	t.Helper()
	d := ports.CustomDomain{Domain: name}
	if err := super.QueryRow(context.Background(), `SELECT id, status FROM custom_domains WHERE domain = $1`, name).
		Scan(&d.ID, &d.Status); err != nil {
		t.Fatal(err)
	}
	return d
}

func domainRow(t *testing.T, super *pgxpool.Pool, name string) (status string, verifiedAt *time.Time) {
	t.Helper()
	if err := super.QueryRow(context.Background(), `SELECT status, verified_at FROM custom_domains WHERE domain = $1`, name).
		Scan(&status, &verifiedAt); err != nil {
		t.Fatal(err)
	}
	return status, verifiedAt
}

// The registration read, still in the status read, is marked verified with the time given:
// a first verification from pending_verification, and a retry from failed (#1384).
func TestDomainVerified_TheRegistrationReadIsVerified(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	domains := &store.PostgresDomainStore{DB: &db.PgxAdapter{Pool: worker}}
	for _, from := range []string{"pending_verification", "failed"} {
		t.Run(from, func(t *testing.T) {
			name := seedDomainsForWork(t, super, from)[0]
			at := time.Now().UTC().Truncate(time.Microsecond)

			if err := domains.UpdateVerified(context.Background(), readDomain(t, super, name), at); err != nil {
				t.Fatal(err)
			}

			status, verifiedAt := domainRow(t, super, name)
			if status != "verified" || verifiedAt == nil || !verifiedAt.Equal(at) {
				t.Fatalf("row from %s is %s verified at %v, want verified at %v", from, status, verifiedAt, at)
			}
		})
	}
}

// The verification handler and the health checker's auto-verify read a domain in
// pending_verification, look up its TXT record, which can take seconds, and then mark it
// verified. A DELETE in between moves the row to removing. Marking it verified then must not
// take it out of removing: the provisioner would provision a domain its owner deleted, and
// removing has no edge back to verified in the domain machine.
func TestDomainVerified_ARowBeingRemovedStaysRemoving(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	ctx := context.Background()
	name := seedDomainsForWork(t, super, "pending_verification")[0]
	domains := &store.PostgresDomainStore{DB: &db.PgxAdapter{Pool: worker}}
	read := readDomain(t, super, name)

	// The DELETE lands while the TXT lookup runs.
	if err := domains.TransitionStatus(ctx, name, "pending_verification", "removing"); err != nil {
		t.Fatal(err)
	}
	err := domains.UpdateVerified(ctx, read, time.Now().UTC())

	if status, _ := domainRow(t, super, name); status != "removing" {
		t.Fatalf("marking a removing domain verified moved it to %s (UpdateVerified returned %v)", status, err)
	}
	if !errors.Is(err, ports.ErrDomainStatusChanged) {
		t.Errorf("UpdateVerified on a row no longer in pending_verification returned %v, want ErrDomainStatusChanged", err)
	}
}

// A verification that read registration A must not mark a later registration B of the same
// name verified: B's owner never published B's token. The lookup can outlast a DELETE of A,
// its removal, and a new POST of the same name.
func TestDomainVerified_ALookupOfAnOldRegistrationDoesNotVerifyTheNextOne(t *testing.T) {
	super := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_RLS_AUDIT_SUPERUSER_URL"))
	worker := poolFor(t, dsnOrSkip(t, "LOOP_RUNTIME_WORKER_DATABASE_URL"))
	ctx := context.Background()
	name := seedDomainsForWork(t, super, "pending_verification")[0]
	domains := &store.PostgresDomainStore{DB: &db.PgxAdapter{Pool: worker}}
	read := readDomain(t, super, name)

	// A is removed and the same name is registered again as B, all during A's lookup.
	var tenantID string
	if err := super.QueryRow(ctx, `DELETE FROM custom_domains WHERE domain = $1 RETURNING tenant_id`, name).
		Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := super.Exec(ctx, `INSERT INTO custom_domains
		(id, tenant_id, project_name, app_name, environment, domain, status, verification_token)
		VALUES ($1, $2, 'my-app', 'api', 'production', $3, 'pending_verification', 'token-b')`,
		"dom-next-"+read.ID, tenantID, name); err != nil {
		t.Fatal(err)
	}
	err := domains.UpdateVerified(ctx, read, time.Now().UTC())

	if status, _ := domainRow(t, super, name); status != "pending_verification" {
		t.Fatalf("a lookup of the old registration moved the new one to %s (UpdateVerified returned %v)", status, err)
	}
	if !errors.Is(err, ports.ErrDomainStatusChanged) {
		t.Errorf("UpdateVerified of a registration that is gone returned %v, want ErrDomainStatusChanged", err)
	}
}
