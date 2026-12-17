// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platform

import (
	"context"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// LabelPostgresParameterGrant names the PostgresParameterGrant a Job checks.
	LabelPostgresParameterGrant = "runtime.getloopscale.com/parameter-grant"

	parameterGrantCheckInterval = 10 * time.Minute
	parameterGrantRetryInterval = time.Minute
	parameterGrantJobHistory    = 3
)

// PostgresParameterGrantReconciler keeps PostgresParameterGrants in place.
type PostgresParameterGrantReconciler struct {
	client.Client
	Reader client.Reader
	Config DatabaseRestoreConfig
	Now    func() time.Time
}

// Reconcile checks one grant.
func (r *PostgresParameterGrantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

func parameterGrantJobName(grant string, start time.Time) string { return "" }
