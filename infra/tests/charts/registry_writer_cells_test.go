// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"reflect"
	"testing"
)

// The tenant operator renews the registry writer token of each cell that delivers by
// operator and may write back that cell's Secret alone: its values name exactly the
// environment's Operator cells. Staging's cell-1 delivers by operator, cell-0 through GitOps.
func TestTenantOperatorRenewsTheRegistryWriterOfEachOperatorCell(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-tenant-operator", stagingOutputs...)
	got, _ := dig(values, "registryWriter", "cells").([]any)
	if want := []any{"cell-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("staging's tenant operator renews the registry writer of %v, want %v, the Operator cells of environments/staging.yaml", got, want)
	}
}

// A cell with no `delivery` delivers through GitOps: preprod names its cells by id alone, and
// its tenant operator renews no writer and may write back no writer Secret.
func TestTenantOperatorRenewsNoRegistryWriterWhereNoCellDeliversByOperator(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-tenant-operator", preprodOutputs...)
	got, ok := dig(values, "registryWriter", "cells").([]any)
	if !ok || len(got) != 0 {
		t.Errorf("preprod's tenant operator has registryWriter.cells %v, want an empty list: no cell of environments/preprod.yaml delivers by operator", dig(values, "registryWriter", "cells"))
	}
}
