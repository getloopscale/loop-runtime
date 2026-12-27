// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellrouting

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RegistryWriterFactory returns, for a cell, a client that acts on the cell as its registry
// writer: the identity alone allowed to create the cell's delivery namespaces and write its
// EnvironmentRegistrations and CellEnvironments (loop-runtime-admission-policies,
// vap-cell-registry.yaml). It is not the client RuntimeClientFactory returns, which acts as
// the identity of the cell's GitOps path and which the cell refuses those writes.
type RegistryWriterFactory interface {
	RegistryWriterFor(ctx context.Context, cellID string) (client.Client, error)
}
