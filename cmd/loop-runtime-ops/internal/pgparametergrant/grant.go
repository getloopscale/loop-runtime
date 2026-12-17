// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package pgparametergrant keeps one role of a CloudNativePG cluster allowed to SET one
// parameter, the check a PostgresParameterGrant asks for (operators/api/v1).
package pgparametergrant

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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

// The names are written into SQL, so only what needs no quoting passes, as the CRD's own
// patterns: a lower-case identifier, and for the parameter an optional class prefix.
var (
	parameterName = regexp.MustCompile(`^[a-z_][a-z0-9_]*(\.[a-z_][a-z0-9_]*)?$`)
	roleName      = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
)

// Cluster runs psql as the superuser on the cluster's pods.
type Cluster interface {
	Primary(ctx context.Context) (string, error)
	SQL(ctx context.Context, pod, database, query string) (string, error)
}

// Ensure grants SET on parameter to role unless the role holds it already. The GRANT goes to
// the primary; a grant is a catalog row, so the replicas follow.
func Ensure(ctx context.Context, c Cluster, parameter, role string) (string, error) {
	if !parameterName.MatchString(parameter) || len(parameter) > 127 {
		return ResultFailed, fmt.Errorf("parameter %q: %w", parameter, ErrInvalidName)
	}
	if !roleName.MatchString(role) || len(role) > 63 {
		return ResultFailed, fmt.Errorf("role %q: %w", role, ErrInvalidName)
	}
	pod, err := c.Primary(ctx)
	if err != nil {
		return ResultFailed, fmt.Errorf("find the primary: %w", err)
	}
	query := func(q string) (bool, error) {
		out, err := c.SQL(ctx, pod, "postgres", q)
		if err != nil {
			return false, err
		}
		switch out {
		case "t":
			return true, nil
		case "f":
			return false, nil
		}
		return false, fmt.Errorf("%s answered %q, want t or f", q, out)
	}

	exists, err := query(fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s')", role))
	if err != nil {
		return ResultFailed, fmt.Errorf("look up role %s: %w", role, err)
	}
	if !exists {
		return ResultRoleMissing, fmt.Errorf("role %q: %w", role, ErrRoleMissing)
	}
	holds := fmt.Sprintf("SELECT has_parameter_privilege('%s', '%s', 'SET')", role, parameter)
	ok, err := query(holds)
	if err != nil {
		return ResultFailed, fmt.Errorf("check SET on %s for %s: %w", parameter, role, err)
	}
	if ok {
		return ResultPresent, nil
	}
	if _, err := c.SQL(ctx, pod, "postgres", fmt.Sprintf(`GRANT SET ON PARAMETER %s TO "%s"`, parameter, role)); err != nil {
		return ResultFailed, fmt.Errorf("grant SET on %s to %s: %w", parameter, role, err)
	}
	ok, err = query(holds)
	if err != nil {
		return ResultFailed, fmt.Errorf("check SET on %s for %s after the grant: %w", parameter, role, err)
	}
	if !ok {
		return ResultFailed, fmt.Errorf("%s still may not SET %s after the grant", role, parameter)
	}
	return ResultGranted, nil
}
