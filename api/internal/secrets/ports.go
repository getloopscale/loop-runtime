// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package secrets is the secret-management feature: storing a tenant's secrets
// and delivering them to its workloads. Its handlers live in secretshttp.
package secrets

import (
	"context"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// SecretStore abstracts secret persistence (DIP).
// Implementations MUST NOT expose secret values in list operations.
type SecretStore interface {
	ListNames(ctx context.Context, tenantID, projectID, env string) ([]ports.SecretMetadata, error)
	Set(ctx context.Context, tenantID, projectID, env, app, name string, value []byte) (created bool, err error)
	Delete(ctx context.Context, tenantID, projectID, env, app, name string) (deleted bool, err error)
}

// SecretK8sSync abstracts the ExternalSecret CR writes that deliver a secret (DIP).
// No value crosses it: External Secrets resolves the value through the broker
// webhook from the store (#1402).
// ref.Project is the canonical M2 namespace segment (per
// pkg/naming.Namespace); the runtime ExternalSecret CR lives at
// loop-runtime-{tenant}-{project}-{env}.
type SecretK8sSync interface {
	CreateSecret(ctx context.Context, ref ports.SecretRef) error
	DeleteSecret(ctx context.Context, ref ports.SecretRef) error
}
