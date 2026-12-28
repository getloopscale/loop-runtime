// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"fmt"
	"maps"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// The series the alerts on the registry writer's token read, one per cell the tenant
// operator holds a writer for (operators/internal/cellrouting).
const (
	registryWriterExpiry          = `loop_runtime_registry_writer_token_expiry_timestamp_seconds`
	registryWriterRenewalFailures = `loop_runtime_registry_writer_token_renewal_failures_total`
)

// RegistryWriterCells returns the IDs of the cells that have a registry writer, in order.
func RegistryWriterCells(cells []PlatformCell) []string {
	ids := []string{}
	for _, c := range cells {
		if c.RegistryWriter {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// withRegistryWriterCells is unseen with the registry writer's series scoped to cells, the
// writer cells deployed on core: each must export both, and with none the alerts cover
// nothing. A selector already in unseen is refused, so it has one way to be judged.
func withRegistryWriterCells(unseen map[string]alertsignals.Unseen, cells []string) (map[string]alertsignals.Unseen, error) {
	out := maps.Clone(unseen)
	for _, selector := range []string{registryWriterExpiry, registryWriterRenewalFailures} {
		if _, ok := out[selector]; ok {
			return nil, fmt.Errorf("%s is excused twice", selector)
		}
		out[selector] = alertsignals.Unseen{
			Reason: "the tenant operator exports one series per cell it holds a registry writer for",
			Scope:  &alertsignals.Scope{Label: "cell", Values: cells},
		}
	}
	return out, nil
}
