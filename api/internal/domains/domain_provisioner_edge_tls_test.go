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
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The provisioner is the render a new custom domain goes through. Where the edge
// terminates TLS, what it pushes routes the domain without asking the cell for a
// certificate for it (#991).
func TestTheProvisionerPushesNoCellCertificateWhereTheEdgeTerminatesTLS(t *testing.T) {
	for _, atEdge := range []bool{false, true} {
		store := newFakeDomainProvisionerStore()
		domain := ports.CustomDomain{
			ID: "dom-1", Domain: "example.com", TenantID: "tn-1",
			ProjectName: "my-app", AppName: "api", Environment: "production",
			Status: "provisioning",
		}
		store.verifiedDomains = []ports.CustomDomain{domain}
		store.activeByApp["tn-1-my-app-api-production"] = []ports.CustomDomain{domain}
		releaseStore := &fakeDomainReleaseReader{releases: map[string]*db.Release{
			"tn-1-my-app-production": {
				ID: "rel-1", BuildID: "build-1", TenantID: "tn-1",
				ProjectID: "my-app", Environment: "production",
				ImageDigest: strPtr(validImageDigest),
			},
		}}
		buildStore := &fakeDomainBuildReader{
			builds: map[string]*db.Build{"build-1": {ID: "build-1", ProjectRef: "proj-0a1b2c3d", CommitSHA: "abc123"}},
			apps:   map[string][]db.BuildAppSpec{"build-1": {{Name: "api", Rendering: "container", Port: 8080}}},
		}
		gitops := &fakeGitOpsProvisioner{}
		provisioner := NewDomainProvisioner(store, releaseStore, buildStore, gitops, &fakeLockerProvisioner{},
			slog.Default(), DomainProvisionerConfig{
				Plans:                 fixedPlan("starter"),
				Interval:              time.Second,
				BaseDomain:            "dev.getloopscale.com",
				RegistryURL:           "registry.example.com",
				ClusterIssuer:         "test-issuer",
				CustomDomainTLSAtEdge: atEdge,
			})

		provisioner.ProcessOnce(context.Background())

		pushed := gitops.lastManifests
		if !strings.Contains(pushed, "Host(`example.com`)") {
			t.Fatalf("atEdge=%v: the pushed manifests do not route example.com:\n%s", atEdge, pushed)
		}
		asksCell := strings.Contains(pushed, "tls-cd-example-com")
		if asksCell == atEdge {
			t.Errorf("atEdge=%v: the pushed manifests ask the cell for a certificate for example.com: %v", atEdge, asksCell)
		}
	}
}
