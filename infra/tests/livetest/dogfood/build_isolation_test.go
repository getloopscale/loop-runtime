// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/buildisolation"
)

func isolatedBuild() []BuildPod {
	no := false
	tenant := func(step string, seccomp map[string]string) BuildPod {
		return BuildPod{
			Name: "wf-" + step, Step: step, Node: "pool-1", NodeOnPool: true,
			ServiceAccount: buildisolation.UntrustedServiceAccount, AutomountToken: &no,
			Labels:      map[string]string{buildisolation.TrustLabelKey: buildisolation.TrustUntrusted},
			MainSeccomp: seccomp, MountsWorkspace: true,
		}
	}
	runtimeDefault := map[string]string{"type": "RuntimeDefault"}
	return []BuildPod{
		{Name: "wf-clone", Step: "clone-repo(0)", Node: "pool-1", NodeOnPool: true, ServiceAccount: "loop-runtime-build-sa", MountsWorkspace: true},
		tenant("install-deps", runtimeDefault),
		tenant("build-apps", runtimeDefault),
		tenant("build-image-api(0)", map[string]string{"type": "Localhost", "localhostProfile": buildisolation.BuildKitSeccompProfile}),
		{Name: "wf-sign", Step: "sign-image-api(0)", Node: "general-1", ServiceAccount: "loop-runtime-build-sa", AutomountToken: &no},
	}
}

func TestBuildIsolationViolations_AcceptsAnIsolatedBuild(t *testing.T) {
	if v := BuildIsolationViolations(isolatedBuild()); len(v) != 0 {
		t.Fatalf("an isolated build has violations: %v", v)
	}
}

func TestBuildIsolationViolations_NamesEachBreak(t *testing.T) {
	yes := true
	for name, tc := range map[string]struct {
		change func([]BuildPod)
		want   string
	}{
		"tenant code off the pool":    {func(p []BuildPod) { p[2].NodeOnPool, p[2].Node = false, "general-1" }, "outside the build pool"},
		"tenant code as the build SA": {func(p []BuildPod) { p[1].ServiceAccount = "loop-runtime-build-sa" }, "as loop-runtime-build-sa"},
		"no trust label":              {func(p []BuildPod) { p[1].Labels = nil }, "tenant egress policy"},
		"a token":                     {func(p []BuildPod) { p[2].AutomountToken = &yes }, "Kubernetes token"},
		"a token mounted anyway":      {func(p []BuildPod) { p[2].MainMountsToken = true }, "Kubernetes token"},
		"buildkit unconfined":         {func(p []BuildPod) { p[3].MainSeccomp = map[string]string{"type": "Unconfined"} }, "seccomp"},
		"a step without seccomp":      {func(p []BuildPod) { p[1].MainSeccomp = nil }, "seccomp"},
		"apparmor unconfined": {func(p []BuildPod) {
			p[3].Annotations = map[string]string{"container.apparmor.security.beta.kubernetes.io/main": "unconfined"}
		}, "AppArmor"},
		"signing on the pool":      {func(p []BuildPod) { p[4].NodeOnPool = true }, "beside tenant code"},
		"signing in the workspace": {func(p []BuildPod) { p[4].MountsWorkspace = true }, "mounts the workspace"},
		"no signing pod":           {func(p []BuildPod) { p[4].Step = "sbom-api" }, "want at least one of each"},
	} {
		t.Run(name, func(t *testing.T) {
			pods := isolatedBuild()
			tc.change(pods)
			v := BuildIsolationViolations(pods)
			if !strings.Contains(strings.Join(v, "\n"), tc.want) {
				t.Fatalf("violations %v, want one that says %q", v, tc.want)
			}
		})
	}
}

func TestBuildPoolNodes_RefusesAPoolNodeWithoutTheTaint(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) {
		return `{"items":[{"metadata":{"name":"pool-1"},"spec":{"taints":[]}}]}`, nil
	}
	if _, err := BuildPoolNodes(context.Background(), kubectl, "build"); err == nil || !strings.Contains(err.Error(), "without the taint") {
		t.Fatalf("err = %v, want the node named without its taint", err)
	}
	empty := func(context.Context, ...string) (string, error) { return `{"items":[]}`, nil }
	if _, err := BuildPoolNodes(context.Background(), empty, "build"); err == nil {
		t.Fatal("a cluster without a build pool passed")
	}
}

func TestPlatformPodsOnBuildPool_NamesWhatIsNeitherABuildNorANodeAgent(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		if strings.Contains(strings.Join(args, " "), "get nodes") {
			return `{"items":[{"metadata":{"name":"pool-1"},"spec":{"taints":[{"key":"` + buildisolation.PoolTaintKey + `","value":"untrusted","effect":"NoSchedule"}]}}]}`, nil
		}
		return `{"items":[` +
			`{"metadata":{"name":"wf-1-build-apps","namespace":"argo","labels":{"workflows.argoproj.io/workflow":"wf-1"}}},` +
			`{"metadata":{"name":"promtail-x","namespace":"monitoring","ownerReferences":[{"kind":"DaemonSet"}]}},` +
			`{"metadata":{"name":"loki-0","namespace":"monitoring","ownerReferences":[{"kind":"StatefulSet"}]}}]}`, nil
	}
	got, err := PlatformPodsOnBuildPool(context.Background(), kubectl, "build")
	if err != nil || len(got) != 1 || got[0] != "monitoring/loki-0 on pool-1" {
		t.Fatalf("PlatformPodsOnBuildPool = %v, %v; want monitoring/loki-0 alone", got, err)
	}
}

func TestBuildIsolationProbeLine_FindsTheProbesLine(t *testing.T) {
	log := "> build\n> node -e ...\n" + BuildIsolationProbeWant + "\ndone\n"
	if got := BuildIsolationProbeLine(log); got != BuildIsolationProbeWant {
		t.Fatalf("BuildIsolationProbeLine = %q, want %q", got, BuildIsolationProbeWant)
	}
	if got := BuildIsolationProbeLine("> node -e \"...console.log('" + BuildIsolationProbeMarker + " k8s-token='+has(...)\n"); got != "" {
		t.Fatalf("the script's own text counted as its output: %q", got)
	}
}

// A build's pods as two polls see them: install-deps is gone by the second, and build-apps has
// succeeded in it.
func TestBuildIsolationCollector_KeepsPodsArgoHasDeleted(t *testing.T) {
	poll := 0
	pod := func(name, node, phase string) string {
		return `{"metadata":{"name":"` + name + `","annotations":{"workflows.argoproj.io/node-name":"wf.` + name + `"}},"status":{"phase":"` + phase + `"},"spec":{"nodeName":"` + node + `"}}`
	}
	kubectl := func(_ context.Context, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "get workflows"):
			return "wf-1", nil
		case strings.Contains(joined, "get nodes"):
			return `{"items":[{"metadata":{"name":"pool-1"},"spec":{"taints":[{"key":"` + buildisolation.PoolTaintKey + `","value":"untrusted","effect":"NoSchedule"}]}}]}`, nil
		case strings.Contains(joined, "get pods"):
			poll++
			if poll == 1 {
				return `{"items":[` + pod("install-deps", "pool-1", "Succeeded") + `,` + pod("build-apps", "pool-1", "Running") + `]}`, nil
			}
			return `{"items":[` + pod("build-apps", "pool-1", "Succeeded") + `]}`, nil
		case strings.Contains(joined, "logs build-apps"):
			return "> node -e x\n" + BuildIsolationProbeWant, nil
		}
		return "", errors.New("unexpected kubectl " + joined)
	}
	var c BuildIsolationCollector
	c.Observe(context.Background(), kubectl, "build", "b")
	if c.Probe != "" {
		t.Fatalf("the probe was read from a build step still running: %q", c.Probe)
	}
	c.Observe(context.Background(), kubectl, "build", "b")
	var steps []string
	for _, p := range c.Pods() {
		steps = append(steps, p.Step+"="+p.Phase)
	}
	if c.Err != nil || strings.Join(steps, " ") != "build-apps=Succeeded install-deps=Succeeded" || c.Probe != BuildIsolationProbeWant {
		t.Fatalf("collector: err %v, pods %v, probe %q", c.Err, steps, c.Probe)
	}
}
