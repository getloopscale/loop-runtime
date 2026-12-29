// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
)

type fixedPlan string

func (p fixedPlan) GetTenantPlan(context.Context, string) (string, error) { return string(p), nil }

// GetLimits answers every plan limit, the 32 MiB body cap among them (#678), as 32.
func (p fixedPlan) GetLimits(context.Context, string, string) (int, int, error) { return 32, 0, nil }

// Adding or removing a domain renders the running release again. Rendered with the plan
// from the source the deploy used, the pods keep their priority class and do not restart
// (getloopscale/loop-runtime#682).
func TestDomainProvisioner_RendersThePlansPriorityClass(t *testing.T) {
	for _, status := range []string{"provisioning", "removing"} {
		t.Run(status, func(t *testing.T) {
			store := newFakeDomainProvisionerStore()
			d := domainInStatus(status)
			if status == "removing" {
				store.removingDomains = append(store.removingDomains, d)
			} else {
				store.verifiedDomains = append(store.verifiedDomains, d)
			}
			releaseStore := &fakeDomainReleaseReader{releases: map[string]*db.Release{
				"tn-1-my-app-production": {
					ID: "rel-1", BuildID: "build-1", TenantID: "tn-1",
					ProjectID: "my-app", Environment: "production",
					ImageDigest: strPtr(validImageDigest),
				},
			}}
			buildStore := &fakeDomainBuildReader{
				builds: map[string]*db.Build{"build-1": {ID: "build-1", ProjectRef: "proj-0a1b2c3d", CommitSHA: "abc123"}},
				apps:   map[string][]db.BuildAppSpec{"build-1": {{Name: "api", Rendering: "container", Replicas: 1}}},
			}
			gitops := &fakeGitOpsProvisioner{}
			provisioner := NewDomainProvisioner(store, releaseStore, buildStore, gitops, &fakeLockerProvisioner{},
				slog.Default(),
				DomainProvisionerConfig{
					Interval: time.Second, BaseDomain: "dev.getloopscale.com",
					RegistryURL: "registry.example.com", ClusterIssuer: "test-issuer",
					Plans: fixedPlan("enterprise"),
				})

			provisioner.ProcessOnce(context.Background())

			if !gitops.pushCalled {
				t.Fatal("expected a push")
			}
			if !strings.Contains(gitops.lastManifests, "priorityClassName: loop-runtime-tenant-enterprise") {
				t.Errorf("the pushed manifests do not carry the enterprise plan's class:\n%s", gitops.lastManifests)
			}
		})
	}
}
