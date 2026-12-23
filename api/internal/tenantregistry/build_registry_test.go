// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// The ECR build registry creates the repository through the tenant's session and mints
// the push credential of the tenant.
func TestECRBuildRegistryActsAsTheTenant(t *testing.T) {
	repos, clients := newRepositories(t)
	push, _, _, _ := newPush(t)
	registry := ECRBuildRegistry{Repositories: repos, Push: push}
	if err := registry.EnsureRepository(context.Background(), "tn-a", "proj-0a1b2c3d", "api"); err != nil {
		t.Fatal(err)
	}
	created := clients.byTenant["tn-a"].created
	if len(created) != 1 || aws.ToString(created[0].RepositoryName) != "loop-runtime-tenants/tn-a/proj-0a1b2c3d/api" {
		t.Errorf("tn-a's session created %+v", created)
	}
	config, err := registry.PushCredential(context.Background(), "tn-a")
	if err != nil || !strings.Contains(string(config), `"auths"`) {
		t.Errorf("config %s, err %v", config, err)
	}
}

// A registry that is not ECR has no repositories to create and one fixed credential.
func TestStaticBuildRegistryHandsOutItsConfig(t *testing.T) {
	registry := StaticBuildRegistry{Config: []byte(`{"auths":{}}`)}
	if err := registry.EnsureRepository(context.Background(), "tn-a", "proj-0a1b2c3d", "api"); err != nil {
		t.Fatal(err)
	}
	if config, err := registry.PushCredential(context.Background(), "tn-a"); err != nil || string(config) != `{"auths":{}}` {
		t.Errorf("config %s, err %v", config, err)
	}
	if _, err := (StaticBuildRegistry{}).PushCredential(context.Background(), "tn-a"); err == nil {
		t.Error("a static registry with no config handed out an empty credential")
	}
}

// The build cache's push time is read through the tenant's session.
func TestECRBuildRegistryReadsWhenTheCacheWasPushed(t *testing.T) {
	repos, clients := newRepositories(t)
	at := time.Date(2026, 12, 23, 12, 5, 0, 0, time.UTC)
	clients.client("tn-a")
	clients.byTenant["tn-a"].cachePushedAt = map[string]time.Time{"loop-runtime-tenants/tn-a/proj-0a1b2c3d/api": at}
	registry := ECRBuildRegistry{Repositories: repos}
	got, ok, err := registry.CachePushedAt(context.Background(), "tn-a", "proj-0a1b2c3d", "api")
	if err != nil || !ok || !got.Equal(at) {
		t.Errorf("CachePushedAt = %s, %v, %v", got, ok, err)
	}
	if _, ok, err := registry.CachePushedAt(context.Background(), "tn-a", "proj-0a1b2c3d", "worker"); err != nil || ok {
		t.Errorf("an app with no cache tag: %v, %v", ok, err)
	}
}
