// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"strings"
	"testing"
)

// ECR does not take BuildKit's default cache export, an image index whose entries are layer
// blobs: every child of an index has to be an image of the repository, so the PUT of
// manifests/buildcache answers 400 and, with ignore-error, the build goes on without a cache.
// The export has to be an image manifest with OCI media types, the format ECR stores.
func TestCacheExportIsAnImageManifestECRStores(t *testing.T) {
	b := &WorkflowBuilder{infraParams: InfraParams{RegistryURL: "registry.example.com"}}
	c, err := b.buildkitContainer(buildkitParams{
		AppName: "api", ImageTag: "registry.example.com/t/p/api:abc", ContextPath: "/workspace/context",
		DockerfilePath: "/workspace/Dockerfile", CacheRef: "registry.example.com/t/p/api:buildcache",
	})
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(c.Args, " ")
	for _, option := range []string{"image-manifest=true", "oci-mediatypes=true", "mode=max", "ignore-error=true"} {
		if !strings.Contains(args, "--export-cache type=registry,ref=registry.example.com/t/p/api:buildcache,") || !strings.Contains(args, option) {
			t.Errorf("the cache export lacks %s: %s", option, args)
		}
	}
}
