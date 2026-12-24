// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The cell names an environment's tenant and project by the IDs the outbox registers
// them under (spec.identity of EnvironmentRegistration, CellEnvironment and
// EnvironmentRelease, and the labels the cell writes from it). The outbox refuses an ID
// the cell's API server would refuse, before it touches the database, so no command is
// recorded that no cell can hold. These cases mirror the CRD's patterns.
func TestRegisterEnvironmentRefusesAnIDTheCellCannotHold(t *testing.T) {
	outbox := &PostgresDeliveryOutbox{} // no database: a refusal must come first
	for _, c := range []struct{ name, tenant, project string }{
		{"a tenant without the tn- prefix", "dout-a", "proj-shop"},
		{"a tenant by UUID", "0a000000-0000-4000-8000-000000000001", "proj-shop"},
		{"an upper case tenant", "tn-Dout-a", "proj-shop"},
		{"a tenant ending in a hyphen", "tn-dout-", "proj-shop"},
		{"a tenant longer than a label value", "tn-" + strings.Repeat("a", 61), "proj-shop"},
		{"an empty project", "tn-dout-a", ""},
		{"a project with an underscore", "tn-dout-a", "proj_shop"},
		{"an upper case project", "tn-dout-a", "Proj-shop"},
		{"a project starting with a hyphen", "tn-dout-a", "-proj"},
		{"a project longer than a label value", "tn-dout-a", strings.Repeat("p", 64)},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := outbox.RegisterEnvironment(context.Background(), c.tenant, c.project, "production", "cell-0")
			if !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
				t.Fatalf("RegisterEnvironment(%q, %q) = %v, want ErrDeliveryInvalidRequest", c.tenant, c.project, err)
			}
		})
	}
}

// Every ID the API hands out has the shape the cell accepts: tenants from provisioning
// and bootstrap, projects from GenerateProjectID and the seeds.
func TestTheAPIsIDsHaveTheShapeTheCellHolds(t *testing.T) {
	for _, tenant := range []string{"tn-dout-a", "tn-0123456789abcdef", "tn-e2etest", "tn-" + strings.Repeat("a", 60)} {
		if err := validateDeliveryIdentity(tenant, "proj-shop"); err != nil {
			t.Errorf("tenant %q: %v", tenant, err)
		}
	}
	for _, project := range []string{GenerateProjectID(), "proj-e2e-project", "p-api-gw-tn-abcde", strings.Repeat("p", 63)} {
		if err := validateDeliveryIdentity("tn-dout-a", project); err != nil {
			t.Errorf("project %q: %v", project, err)
		}
	}
}
