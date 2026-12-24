// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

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

	// The DELETE lands while the TXT lookup runs.
	if err := domains.TransitionStatus(ctx, name, "pending_verification", "removing"); err != nil {
		t.Fatal(err)
	}
	err := domains.UpdateVerified(ctx, name, "pending_verification", time.Now().UTC())

	var status string
	if qerr := super.QueryRow(ctx, `SELECT status FROM custom_domains WHERE domain = $1`, name).Scan(&status); qerr != nil {
		t.Fatal(qerr)
	}
	if status != "removing" {
		t.Fatalf("marking a removing domain verified moved it to %s (UpdateVerified returned %v)", status, err)
	}
	if err == nil {
		t.Error("UpdateVerified on a row no longer in pending_verification returned no error, so the caller reports it verified")
	}
}
