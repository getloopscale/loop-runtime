// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"strings"
	"testing"
)

// The image step tells the API whether it exported the build cache, so the API checks the
// export only for a build that asked for it: a --no-cache build exports none.
func TestBuildImageStepReportsWhetherItExportsTheCache(t *testing.T) {
	for _, noCache := range []bool{false, true} {
		b := &WorkflowBuilder{infraParams: InfraParams{RegistryURL: "registry.example.com"}}
		c, err := b.buildkitContainer(buildkitParams{
			AppName: "api", ImageTag: "registry.example.com/t/p/api:abc", ContextPath: "/workspace/context",
			DockerfilePath: "/workspace/Dockerfile", CacheRef: "registry.example.com/t/p/api:buildcache", NoCache: noCache,
		})
		if err != nil {
			t.Fatal(err)
		}
		param := findOutputParam(c, CacheExportOutput)
		if param == nil || param.ValueFrom == nil || param.ValueFrom.Path != cacheExportPath {
			t.Fatalf("no-cache=%v: output %q is %+v, want it read from %s", noCache, CacheExportOutput, param, cacheExportPath)
		}
		want := CacheExportRequested
		if noCache {
			want = CacheExportSkipped
		}
		if script := c.Command[3]; !strings.Contains(script, "printf '%s' '"+want+"' > "+cacheExportPath) {
			t.Errorf("no-cache=%v: the script does not write %q to %s", noCache, want, cacheExportPath)
		}
	}
}
