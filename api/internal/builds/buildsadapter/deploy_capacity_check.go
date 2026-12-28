// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildsadapter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// DemandChecker is the read-only capacity check of placement
// (*placement.RoundRobinEngine.CheckDemand).
type DemandChecker interface {
	CheckDemand(ctx context.Context, req placement.AdmitRequest) error
}

// DeployCapacityCheck implements buildshttp.CapacityChecker: the demand a
// deploy request's apps render, checked against the tenant's cell (#1027).
type DeployCapacityCheck struct {
	Capacity DemandChecker
	// LeanResources is Config.LeanResources, which the render of the release
	// will use.
	LeanResources bool
}

var _ buildshttp.CapacityChecker = (*DeployCapacityCheck)(nil)

// CheckDeploy implements buildshttp.CapacityChecker.
func (c *DeployCapacityCheck) CheckDeploy(ctx context.Context, tenantID, projectID, environment string, apps []buildshttp.AppInput) (time.Duration, error) {
	inputs := make([]manifests.AppManifestInput, 0, len(apps))
	for _, a := range apps {
		if a.Type == deploycontracts.AppTypeRun {
			continue // a run holds capacity only while a workflow runs it, reserved at its start
		}
		in := manifests.AppManifestInput{Name: a.Name, Type: a.Type, Port: a.Port, Replicas: a.Replicas, ImageRef: "registry.invalid/" + a.Name + ":check"}
		if in.Type != manifests.ServiceTypeWorker && in.Port == 0 {
			in.Port = 8080
		}
		if a.Autoscaling != nil {
			in.Autoscaling = &manifests.AutoscalingConfig{MinReplicas: a.Autoscaling.MinReplicas(), MaxReplicas: a.Autoscaling.Max, TargetCPU: a.Autoscaling.TargetCPU}
		}
		inputs = append(inputs, in)
	}
	demand, err := manifests.AppsDemand(inputs, c.LeanResources)
	if err != nil {
		return 0, fmt.Errorf("deploy capacity: demand of the request's apps: %w", err)
	}
	err = c.Capacity.CheckDemand(ctx, placement.AdmitRequest{
		TenantID: tenantID, ProjectID: projectID, Environment: environment,
		Demand: placement.Demand(demand), Reason: placement.RefusalDeploy,
	})
	var refusal *placement.CapacityError
	if errors.As(err, &refusal) {
		return placement.CapacityRetryAfter, refusal.Problem()
	}
	return 0, err
}
