// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

// selfHostedStoreEnv names the external S3-compatible store a self-hosted render reads:
// the platform runs no object store of its own, so those profiles need one.
var selfHostedStoreEnv = []string{"LOOP_RUNTIME_S3_ENDPOINT=https://objects.example.test:9597"}

// A self-hosted install that names no object store stops at render, before anything
// reaches a cluster, instead of starting builds that cannot fetch their sources.
func TestSelfHostedRenderRefusesAnInstallWithoutAnObjectStore(t *testing.T) {
	for _, env := range []string{"standalone", "standalone-multi", "standalone-public"} {
		t.Run(env, func(t *testing.T) {
			_, stderr, err := helmfileRunResult(t, []string{"LOOP_RUNTIME_S3_ENDPOINT="},
				"-f", "infra/helmfile/build.helmfile.yaml.gotmpl", "-e", env,
				"--selector", "name=loop-runtime-build-cwts", "template")
			if err == nil {
				t.Fatal("the build release rendered with no object store endpoint")
			}
			if !strings.Contains(stderr, "objectStorage") {
				t.Errorf("the refusal does not name objectStorage:\n%s", truncate(stderr, 1500))
			}
		})
	}
}

// The store's address reaches every consumer: the build steps, and the port of a store
// off 443 is opened in the build pods' egress policy.
func TestSelfHostedBuildStepsReachTheNamedStore(t *testing.T) {
	rendered := helmfileTemplate(t, "build.helmfile.yaml.gotmpl", "standalone-multi", "loop-runtime-build-cwts",
		"charts/loop-runtime-build-cwts", selfHostedStoreEnv...)
	cwt := renderedObject(t, rendered, "ClusterWorkflowTemplate", "loop-runtime-clone")
	if cwt == nil {
		t.Fatal("no loop-runtime-clone ClusterWorkflowTemplate in the standalone-multi render")
	}
	if !strings.Contains(renderYAML(t, cwt), "https://objects.example.test:9597") {
		t.Error("the clone step does not receive the store endpoint")
	}
	policy := renderedObject(t, rendered, "NetworkPolicy", "build-pod-egress")
	if policy == nil {
		t.Fatal("no build-pod-egress NetworkPolicy in the standalone-multi render")
	}
	if !strings.Contains(renderYAML(t, policy), "port: 9597") {
		t.Error("the build egress policy does not open the store's port 9597")
	}
}
