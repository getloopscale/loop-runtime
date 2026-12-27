// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellrouting

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// CellDelivery is how the cell receives its releases, from the ClusterCredentials of the
// platform namespace that name it: the record the API places tenants by. Two credentials that
// disagree are an error.
func CellDelivery(ctx context.Context, mgmt client.Reader, cellID string) (loopruntimev1.CellDelivery, error) {
	// The legacy single cluster has no ClusterCredential (RuntimeClientFactory): it delivers
	// through GitOps.
	if cellID == "" {
		return loopruntimev1.CellDeliveryGitOps, nil
	}
	var list loopruntimev1.ClusterCredentialList
	if err := mgmt.List(ctx, &list, client.InNamespace(constants.NamespacePlatformSystem)); err != nil {
		return "", fmt.Errorf("cell %s: list ClusterCredentials: %w", cellID, err)
	}
	var mode loopruntimev1.CellDelivery
	found := false
	for i := range list.Items {
		cc := &list.Items[i]
		if cc.Spec.CellID != cellID {
			continue
		}
		m := cc.Spec.Delivery
		if m == "" {
			m = loopruntimev1.CellDeliveryGitOps
		}
		if found && m != mode {
			return "", fmt.Errorf("cell %s: its ClusterCredentials disagree on its delivery (%s and %s)", cellID, mode, m)
		}
		mode, found = m, true
	}
	// A cell no credential names has no record of delivering by operator, and the delivery
	// path needs that record: it stays on the GitOps path, where the cell's runtime client
	// reports the missing credential.
	if !found {
		return loopruntimev1.CellDeliveryGitOps, nil
	}
	return mode, nil
}
