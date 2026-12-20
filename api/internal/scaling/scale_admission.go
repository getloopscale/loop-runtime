// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// ScaleProposal is the scaling config of one app that a scale request is
// about to save.
type ScaleProposal struct {
	TenantID, ProjectID, Environment, AppName string
	MinReplicas, MaxReplicas                  int32
	TargetCPUPct, TargetMemoryPct             *int32
	ScaleToZero                               bool
}

// AdmitScale admits, on the tenant's cell, the running release rendered with
// proposal in place of its app's saved config, before the handler saves it
// (#1027). A refusal is a *placement.CapacityError and nothing is reserved;
// an admitted scale reserves its growth now, so the delivery that follows the
// save admits no more and a concurrent request sees the room as taken. It
// admits everything when no capacity is wired or nothing runs.
func (s *ReleaseScaler) AdmitScale(ctx context.Context, proposal ScaleProposal) error {
	if s.Capacity == nil {
		return nil
	}
	release, err := s.Releases.GetActiveByEnv(ctx, proposal.TenantID, proposal.ProjectID, proposal.Environment)
	if err != nil {
		return fmt.Errorf("scaling: read running release of %s/%s: %w", proposal.ProjectID, proposal.Environment, err)
	}
	if release == nil {
		return nil
	}
	input, _, err := s.releaseRenderInputWith(ctx, release, proposedConfigs{base: s.Configs, proposal: proposal})
	if err != nil {
		return err
	}
	demand, err := manifests.Demand(input)
	if err != nil {
		return fmt.Errorf("scaling: demand of release %s with the proposed scale: %w", release.ID, err)
	}
	return s.Capacity.AdmitDemand(ctx, placement.AdmitRequest{
		TenantID: proposal.TenantID, ProjectID: proposal.ProjectID, Environment: proposal.Environment,
		Demand: placement.Demand(demand), Reason: placement.RefusalScale,
	})
}

// proposedConfigs reads the saved scaling configs, with proposal in place of
// the one of its app.
type proposedConfigs struct {
	base     ScalingConfigReader
	proposal ScaleProposal
}

func (p proposedConfigs) GetByApp(ctx context.Context, tenantID, projectID, environment, appName string) (*store.ScalingConfig, error) {
	q := p.proposal
	if tenantID == q.TenantID && projectID == q.ProjectID && environment == q.Environment && appName == q.AppName {
		return &store.ScalingConfig{
			TenantID: q.TenantID, ProjectID: q.ProjectID, Environment: q.Environment, AppName: q.AppName,
			MinReplicas: q.MinReplicas, MaxReplicas: q.MaxReplicas,
			TargetCPUPct: q.TargetCPUPct, TargetMemoryPct: q.TargetMemoryPct, ScaleToZero: q.ScaleToZero,
		}, nil
	}
	return p.base.GetByApp(ctx, tenantID, projectID, environment, appName)
}
