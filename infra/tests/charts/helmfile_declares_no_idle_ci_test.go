// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"testing"
)

// The CI proof of concept of 2026-05 (Argo Events behind a Gitea webhook, workflows in
// the argo-ci namespace) never got a consumer: no Sensor, EventSource or
// WorkflowTemplate was ever written, and nothing submits to argo-ci. Its three releases
// still ran two controllers on the build cluster, and argo-ci's NetworkPolicy would
// have cut a workflow off a private API server once preprod enforces NetworkPolicy
// (#712). They were removed; this keeps them from coming back without a consumer.
var retiredCIReleases = map[string]string{
	"argo-ci-namespace": "argo-ci",
	"argo-events":       "argo-events",
	"argo-events-bus":   "argo-events",
}

func TestNoPlatformHelmfileDeclaresTheIdleCIReleases(t *testing.T) {
	for _, env := range declaredPlatformEnvironments(t) {
		for _, helmfile := range platformHelmfiles {
			if !installsHelmfile(t, env, helmfile) {
				continue
			}
			t.Run(env+"/"+helmfile, func(t *testing.T) {
				t.Parallel()
				out := helmfileRun(t, []string{"LOOP_RUNTIME_DB_PASSWORD=unused", "LOOP_RUNTIME_CELL_CONTEXT=k3d-loop-runtime-cell-0",
					"LOOP_RUNTIME_CORE_API_ALB_DNS_NAME=unused", "LOOP_RUNTIME_CORE_API_INTERNAL_URL=https://unused",
					"LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME=unused"},
					"-f", "infra/helmfile/"+helmfile, "-e", env, "list", "--output=json")
				var releases []listedRelease
				if err := json.Unmarshal([]byte(out), &releases); err != nil {
					t.Fatalf("decode helmfile list output: %v\n%s", err, truncate(out, 500))
				}
				if len(releases) == 0 {
					t.Fatalf("helmfile list returned no releases for %s/%s; the assertion below would pass vacuously", env, helmfile)
				}
				for _, r := range releases {
					if _, retired := retiredCIReleases[r.Name]; retired {
						t.Errorf("release %s/%s (installed=%t) is declared; the CI proof of concept has no consumer (#712). "+
							"Bring it back together with the Sensor or WorkflowTemplate that uses it", r.Namespace, r.Name, r.Installed)
					}
				}
			})
		}
	}
}
