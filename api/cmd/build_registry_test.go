// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
)

// Without ECR the API starts only with a static registry config, and every build pushes
// with it.
func TestBuildRegistryWithoutECRNeedsTheStaticConfig(t *testing.T) {
	if _, err := newBuildRegistry(context.Background(), config.Config{}); err == nil || !strings.Contains(err.Error(), "LOOP_RUNTIME_BUILD_REGISTRY_CONFIG") {
		t.Errorf("err = %v, want one naming LOOP_RUNTIME_BUILD_REGISTRY_CONFIG", err)
	}
	registry, err := newBuildRegistry(context.Background(), config.Config{BuildRegistryConfig: `{"auths":{}}`})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := registry.PushCredential(context.Background(), "tn-a"); err != nil || string(got) != `{"auths":{}}` {
		t.Errorf("credential %s, err %v", got, err)
	}
}

// A static config that is not a Docker config is refused at startup, not at the first push.
func TestBuildRegistryRefusesAStaticConfigThatIsNotJSON(t *testing.T) {
	if _, err := newBuildRegistry(context.Background(), config.Config{BuildRegistryConfig: "auths"}); err == nil {
		t.Error("a static registry config that is not JSON was accepted")
	}
}

// The static config is a Docker config: a JSON object whose auths is an object. Anything
// else would reach BuildKit and fail at the first push of the first build.
func TestBuildRegistryRefusesAStaticConfigThatIsNotADockerConfig(t *testing.T) {
	for _, bad := range []string{`{"x":1}`, `{"auths":[]}`, `[]`} {
		if _, err := newBuildRegistry(context.Background(), config.Config{BuildRegistryConfig: bad}); err == nil {
			t.Errorf("the static registry config %s was accepted", bad)
		}
	}
	drill := `{"auths":{"registry.digitalocean.com":{"auth":"dG9rZW46dG9rZW4="}}}`
	registry, err := newBuildRegistry(context.Background(), config.Config{BuildRegistryConfig: drill})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := registry.PushCredential(context.Background(), "tn-a"); string(got) != drill {
		t.Errorf("credential %s", got)
	}
}
