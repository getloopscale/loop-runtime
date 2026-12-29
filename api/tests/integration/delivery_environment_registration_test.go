// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/environments"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// The environment create path against the delivery outbox on a real PostgreSQL: an
// environment gets a row in delivery_environments only when its tenant's cell delivers by
// operator, and the record on its Tenant entry carries that row's UUID and epoch.

type registrationEntries struct {
	plain     int
	delivered map[string]apiv1.EnvironmentDelivery
}

func (e *registrationEntries) AddEnvironment(context.Context, string, string, string) error {
	e.plain++
	return nil
}

func (e *registrationEntries) AddDeliveredEnvironment(_ context.Context, _, project, envName string, d apiv1.EnvironmentDelivery) error {
	e.delivered[project+"/"+envName] = d
	return nil
}

func (e *registrationEntries) HasProjectEnvironment(context.Context, string, string, string) (bool, error) {
	return false, nil
}

func (e *registrationEntries) AuthorizeDeliveryRoutes(context.Context, string, string, string, []string, []string) (bool, error) {
	return false, errors.New("this test authorizes no hosts")
}

type registrationPlacement struct{ cell string }

func (p registrationPlacement) TenantPlacement(context.Context, string) (string, string, error) {
	return p.cell, "pro", nil
}

type registrationCells map[string]placement.CellDelivery

func (c registrationCells) CellDelivery(_ context.Context, cellID string) (placement.CellDelivery, error) {
	return c[cellID], nil
}

type registrationPlans struct{}

func (registrationPlans) GetLimits(_ context.Context, _, metric string) (int, int, error) {
	return map[string]int{"max_replicas_per_service": 5, "vcpu_millicores": 2000, "ram_mb": 2048}[metric], 0, nil
}

func (f deliveryOutboxFixture) deliveryEnvironmentRows(t *testing.T, tenant string) map[string]string {
	t.Helper()
	rows, err := f.admin.Query(context.Background(),
		`SELECT project_id || '/' || environment, environment_uid::text FROM delivery_environments WHERE tenant_id = $1`, tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, uid string
		if err := rows.Scan(&name, &uid); err != nil {
			t.Fatal(err)
		}
		out[name] = uid
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEnvironmentCreateRegistersOnlyInACellThatDeliversByOperator(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	cells := registrationCells{"cell-0": placement.DeliveryGitOps, "cell-1": placement.DeliveryOperator}
	create := func(cell, tenant, project, env string) *registrationEntries {
		t.Helper()
		entries := &registrationEntries{delivered: map[string]apiv1.EnvironmentDelivery{}}
		d := &environments.DeliveryRegistration{
			Entries: entries, Tenants: registrationPlacement{cell: cell}, Cells: cells,
			Registrar: f.outbox, Plans: registrationPlans{},
		}
		if err := d.AddEnvironment(asTenant(tenant), tenant, project, env); err != nil {
			t.Fatalf("create %s/%s in %s: %v", project, env, cell, err)
		}
		return entries
	}

	gitops := create("cell-0", doutOther, "proj-shop", "production")
	if gitops.plain != 1 || len(gitops.delivered) != 0 {
		t.Errorf("the GitOps create wrote %d plain and %d delivered entries, want one plain", gitops.plain, len(gitops.delivered))
	}
	if rows := f.deliveryEnvironmentRows(t, doutOther); len(rows) != 0 {
		t.Errorf("an environment in a GitOps cell has delivery rows %v, want none", rows)
	}

	operator := create("cell-1", doutTenant, "proj-shop", "production")
	record, ok := operator.delivered["proj-shop/production"]
	if !ok || operator.plain != 0 {
		t.Fatalf("the Operator create wrote %d plain entries and the records %v, want the record alone", operator.plain, operator.delivered)
	}
	rows := f.deliveryEnvironmentRows(t, doutTenant)
	if len(rows) != 1 || rows["proj-shop/production"] != record.Identity.EnvironmentUID {
		t.Errorf("delivery rows %v, want one for proj-shop/production with the record's UUID %s", rows, record.Identity.EnvironmentUID)
	}
	if record.CellID != "cell-1" || record.PlacementEpoch < 1 {
		t.Errorf("the record is in cell %q at epoch %d, want cell-1 and a placement epoch", record.CellID, record.PlacementEpoch)
	}
}
