// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"testing"
)

// The console's readiness is /ready, which answers 503 while the database does not answer
// its ping, and its liveness stays /health, which does not ask the database: a console
// that has lost its database gets no traffic, and is not restarted for it. With /health
// as readiness, a console whose first connections were refused (a new pod on k3s, which
// the network policy in front of platform-postgres admits a moment late) was Ready
// without its database (#1991).
func TestEveryLoopConsoleIsReadyOnlyWithItsDatabase(t *testing.T) {
	checked := 0
	for _, env := range helmfileEnvironments(t) {
		// An environment whose loop-console refuses to render today is named in notRendered.
		if !installsRelease(t, "core.helmfile.yaml.gotmpl", env, "loop-console") || slices.Contains(notRendered[env], "loop-console") {
			continue
		}
		out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "loop-console", "charts/loop-console", environmentOutputs(env)...)
		for _, d := range renderedObjectsOfKind(t, out, "Deployment") {
			if name, _ := dig(d, "metadata", "name").(string); name != "loop-console" {
				continue
			}
			containers, _ := dig(d, "spec", "template", "spec", "containers").([]any)
			if len(containers) == 0 {
				t.Fatalf("%s: loop-console renders no container", env)
			}
			c := containers[0]
			if got, _ := dig(c, "readinessProbe", "httpGet", "path").(string); got != "/ready" {
				t.Errorf("%s: loop-console readinessProbe path = %q, want /ready, which checks the database", env, got)
			}
			if got, _ := dig(c, "livenessProbe", "httpGet", "path").(string); got != "/health" {
				t.Errorf("%s: loop-console livenessProbe path = %q, want /health, which does not ask the database", env, got)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no environment installs loop-console, so this test judged nothing")
	}
}
