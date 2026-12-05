// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// `loop-runtime-ops seed data-plane-admin-keys` writes, for each data-plane service staging deploys, one
// Secret in loop-runtime-system holding both the service's address and loop-console's
// platform-admin key on it. loop-console reads each whole and optionally: before the seed
// runs (the first deploy after a rebuild) the Secret is absent, and loop-console, which
// refuses to start in production mode with an address and no key, starts with neither.
func TestStaging_ConsoleReadsTheDataPlaneSecretsTheSeedWrites(t *testing.T) {
	cloud := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-console", "charts/loop-console", stagingOutputs...)
	deployment := renderedObject(t, cloud, "Deployment", "loop-console")
	if deployment == nil {
		t.Fatal("no Deployment loop-console")
	}
	optional := map[string]bool{}
	containers, _ := dig(deployment, "spec", "template", "spec", "containers").([]any)
	for _, c := range containers {
		sources, _ := dig(c, "envFrom").([]any)
		for _, s := range sources {
			name, _ := dig(s, "secretRef", "name").(string)
			if name != "" {
				optional[name] = dig(s, "secretRef", "optional") == true
			}
		}
	}
	for _, secret := range []string{
		"loopguardrails-platform-admin", "loopprompt-platform-admin",
		"loopmem-platform-admin", "looprag-platform-admin", "looptrace-platform-admin",
	} {
		isOptional, mounted := optional[secret]
		if !mounted {
			t.Errorf("loop-console does not read %s, where the seed keeps its address and key", secret)
			continue
		}
		if !isOptional {
			t.Errorf("loop-console requires %s, which does not exist until the seed runs after the deploy", secret)
		}
	}
}
