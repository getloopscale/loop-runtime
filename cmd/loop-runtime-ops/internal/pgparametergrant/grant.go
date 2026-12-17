// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package pgparametergrant keeps one role of a CloudNativePG cluster allowed to SET one
// parameter, the check a PostgresParameterGrant asks for (operators/api/v1).
package pgparametergrant

import (
	"context"
	"errors"
)

// Results, as the platform operator reads them (operators/api/v1 PostgresParameterGrantResult*).
const (
	ResultPresent     = "present"
	ResultGranted     = "granted"
	ResultRoleMissing = "role_missing"
	ResultFailed      = "failed"
)

var (
	// ErrRoleMissing: the cluster has no such role.
	ErrRoleMissing = errors.New("role does not exist")
	// ErrInvalidName: the parameter or the role is not a plain lower-case identifier.
	ErrInvalidName = errors.New("not a plain identifier")
)

// Cluster runs psql as the superuser on the cluster's pods.
type Cluster interface {
	Primary(ctx context.Context) (string, error)
	SQL(ctx context.Context, pod, database, query string) (string, error)
}

// Ensure grants SET on parameter to role unless the role holds it already.
func Ensure(ctx context.Context, c Cluster, parameter, role string) (string, error) {
	return ResultFailed, errors.New("not implemented")
}
