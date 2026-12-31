// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"strings"
	"testing"
)

// prod-host.sh diff and sync run core's helmfile for one release of core-selectors.txt, on
// k3s's own kubeconfig and context: the helmfile's default context is the local k3d core, which
// the machine does not have.

func TestProdHostSyncRunsTheHelmfileOnK3sContext(t *testing.T) {
	h := newProdHost(t, nil)
	out, err := h.run("sync", "loopprompt")
	if err != nil {
		t.Fatalf("sync loopprompt: %v\n%s", err, out)
	}
	calls := h.stub.calls()
	want := "-e prod-host -l name=loopprompt sync context=default kubeconfig=" + h.path("etc/rancher/k3s/k3s.yaml")
	if !strings.Contains(calls, "core.helmfile.yaml.gotmpl "+want) {
		t.Errorf("sync did not run core's helmfile for loopprompt on k3s's context:\n%s", calls)
	}
}

func TestProdHostDiffComparesTheRenderedReleaseWithTheCluster(t *testing.T) {
	h := newProdHost(t, nil)
	out, err := h.run("diff", "loopprompt")
	if err != nil {
		t.Fatalf("diff loopprompt: %v\n%s", err, out)
	}
	calls := h.stub.calls()
	// The two ends of the pipe start together, so only what reached kubectl diff tells the
	// order.
	if !strings.Contains(calls, "-l name=loopprompt template --skip-deps context=default") {
		t.Errorf("diff must render the release on k3s's context:\n%s", calls)
	}
	if got := h.stub.file("diffed"); got != "kind: Deployment\n" {
		t.Errorf("kubectl diff got %q, want the rendered release", got)
	}
	if strings.Contains(calls, " sync ") {
		t.Errorf("diff changed the cluster:\n%s", calls)
	}
}

func TestProdHostSyncRefusesAReleaseProdHostDoesNotSync(t *testing.T) {
	h := newProdHost(t, nil)
	for _, release := range []string{"argocd", "loopp", ""} {
		out, err := h.run("sync", release)
		if err == nil || !strings.Contains(out, "core-selectors.txt") {
			t.Errorf("sync %q: err = %v, want a refusal naming core-selectors.txt:\n%s", release, err, out)
		}
	}
	if strings.Contains(h.stub.calls(), "helmfile") {
		t.Errorf("a refused sync ran helmfile:\n%s", h.stub.calls())
	}
}
