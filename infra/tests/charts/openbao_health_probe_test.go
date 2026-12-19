// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

func openbaoHealthJob(t *testing.T, env string, extraEnv ...string) map[string]any {
	t.Helper()
	for _, j := range coreScrapeJobs(t, env, extraEnv...) {
		if j["job_name"] == "openbao" {
			return j
		}
	}
	return nil
}

// VaultSealedOrDown had no signal: nothing scraped OpenBao, so it fired while OpenBao was
// fine and would have said nothing new in an outage (#534). Core now probes its health at
// the address the API uses, with a module the exporter really has.
func TestStagingCorePrometheusProbesOpenBaoWhereTheAPIReachesIt(t *testing.T) {
	job := openbaoHealthJob(t, "staging", stagingOutputs...)
	if job == nil {
		t.Fatal("the staging core Prometheus has no openbao job")
	}
	targets := staticTargets(job)
	if len(targets) != 1 {
		t.Fatalf("targets = %v, want one", targets)
	}
	api := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-api", stagingOutputs...)
	addr, _ := dig(api, "config", "openbaoVaultAddr").(string)
	if addr == "" || !strings.HasPrefix(targets[0], addr+"/v1/sys/health") {
		t.Errorf("the probe asks %s, and the API reaches OpenBao at %q", targets[0], addr)
	}
	module, _ := dig(job, "params", "module", 0).(string)
	exporter := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "blackbox-exporter", stagingOutputs...)
	if module == "" || dig(exporter, "config", "modules", module) == nil {
		t.Errorf("the job uses the module %q, which the blackbox exporter's config does not define", module)
	}
}

func TestDevCorePrometheusDoesNotProbeOpenBao(t *testing.T) {
	if job := openbaoHealthJob(t, "dev"); job != nil {
		t.Errorf("dev probes an OpenBao it does not run: %v", job)
	}
}

func TestPreprodCorePrometheusProbesOpenBaoWhereTheAPIReachesIt(t *testing.T) {
	job := openbaoHealthJob(t, "preprod", preprodOutputs...)
	if job == nil {
		t.Fatal("the preprod core Prometheus has no openbao job")
	}
	targets := staticTargets(job)
	api := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-api", preprodOutputs...)
	addr, _ := dig(api, "config", "openbaoVaultAddr").(string)
	if len(targets) != 1 || addr == "" || !strings.HasPrefix(targets[0], addr+"/v1/sys/health") {
		t.Errorf("the probe asks %v, and the API reaches OpenBao at %q", targets, addr)
	}
}
