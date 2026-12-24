// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/buildisolation"
)

// The build pool (#1376). The steps that run tenant code, and the ones that share their workspace
// volume, run on nodes labelled and tainted with pkg/buildisolation's names, under their own
// ServiceAccount and egress policy, while the platform stays off those nodes. The workflow builder
// renders the steps (api/internal/builds/argo); these tests hold the charts to the same names.

func buildPoolToleration(t *testing.T, where string, tolerations any) bool {
	t.Helper()
	for _, tol := range asSlice(tolerations) {
		key, op := fmt.Sprint(dig(tol, "key")), fmt.Sprint(dig(tol, "operator"))
		effect := dig(tol, "effect")
		if op == "Exists" && dig(tol, "key") == nil && (effect == nil || effect == "NoSchedule") {
			t.Errorf("%s tolerates every taint, the build pool's too", where)
			return true
		}
		if key == buildisolation.PoolTaintKey && (op == "Exists" || fmt.Sprint(dig(tol, "value")) == buildisolation.PoolUntrusted) {
			return true
		}
	}
	return false
}

func TestTheSharedWorkspaceStepsRunOnTheBuildPool(t *testing.T) {
	for _, env := range []string{"staging", "preprod"} {
		t.Run(env, func(t *testing.T) {
			outputs := stagingOutputs
			if env == "preprod" {
				outputs = preprodOutputs
			}
			rendered := helmfileTemplate(t, "build.helmfile.yaml.gotmpl", env, "loop-runtime-build-cwts", "charts/loop-runtime-build-cwts", outputs...)
			cwts := renderedObjectsOfKind(t, rendered, "ClusterWorkflowTemplate")
			if len(cwts) < 3 {
				t.Fatalf("%d ClusterWorkflowTemplates rendered, want the clone and the two cache steps", len(cwts))
			}
			for _, cwt := range cwts {
				for _, tmpl := range asSlice(dig(cwt, "spec", "templates")) {
					name := fmt.Sprint(dig(tmpl, "name"))
					if got := dig(tmpl, "nodeSelector", buildisolation.PoolLabelKey); got != buildisolation.PoolUntrusted {
						t.Errorf("%s selects %s=%v, want %s: it mounts the workspace the tenant's steps write", name, buildisolation.PoolLabelKey, got, buildisolation.PoolUntrusted)
					}
					if !buildPoolToleration(t, name, dig(tmpl, "tolerations")) {
						t.Errorf("%s does not tolerate the build pool's taint %s, so it cannot run beside the workspace", name, buildisolation.PoolTaintKey)
					}
				}
			}
		})
	}
}

// Nothing of the platform runs where tenant code runs, except the log shipper, whose logs the
// console reads, the node exporter, the node's own agents and the profile writer.
func TestOnlyTheNodeAgentsTolerateTheBuildPool(t *testing.T) {
	mayTolerate := map[string]bool{"promtail": true, "build-node-profiles": true}
	for _, env := range []string{"staging", "preprod"} {
		t.Run(env, func(t *testing.T) {
			outputs := stagingOutputs
			if env == "preprod" {
				outputs = preprodOutputs
			}
			all := helmfileAllValues(t, "build.helmfile.yaml.gotmpl", env, outputs...)
			for release, values := range all {
				name := path.Base(release)
				var paths [][]any
				collectTolerations(values, nil, &paths)
				for _, p := range paths {
					where := fmt.Sprintf("%s %v", release, p)
					if buildPoolToleration(t, where, dig(values, p...)) && !mayTolerate[name] {
						t.Errorf("%s tolerates the build pool's taint: a platform workload would share a node with tenant code", where)
					}
				}
			}
			if !buildPoolToleration(t, "promtail", dig(all["monitoring/promtail"], "tolerations")) {
				t.Error("promtail does not run on the build pool, so the console would show no build log")
			}
		})
	}
}

// collectTolerations finds every `tolerations` key in a release's values.
func collectTolerations(node any, at []any, out *[][]any) {
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			p := append(slices.Clone(at), k)
			if k == "tolerations" {
				*out = append(*out, p)
				continue
			}
			collectTolerations(child, p, out)
		}
	case []any:
		for i, child := range v {
			collectTolerations(child, append(slices.Clone(at), i), out)
		}
	}
}

func TestTenantCodeEgressReachesNothingPrivate(t *testing.T) {
	for _, tc := range []struct {
		env, registryPort string
		outputs           []string
		registry          []string
	}{
		{"staging", "9597", stagingOutputs, []string{"172.29.0.1/32"}},
		{"preprod", "443", preprodOutputs, func() []string {
			var out []string
			for _, a := range strings.Split(preprodRegistryEndpointAddresses, ",") {
				out = append(out, a+"/32")
			}
			return out
		}()},
	} {
		t.Run(tc.env, func(t *testing.T) {
			rendered := helmfileTemplate(t, "build.helmfile.yaml.gotmpl", tc.env, "loop-runtime-build-cwts", "charts/loop-runtime-build-cwts", tc.outputs...)
			trusted := renderedObject(t, rendered, "NetworkPolicy", "build-pod-egress")
			excluded := false
			for _, e := range asSlice(dig(trusted, "spec", "podSelector", "matchExpressions")) {
				if dig(e, "key") == buildisolation.TrustLabelKey && dig(e, "operator") == "DoesNotExist" {
					excluded = true
				}
			}
			if !excluded {
				t.Errorf("build-pod-egress also selects the pods labelled %s: policies add up, so tenant code would get its rules", buildisolation.TrustLabelKey)
			}

			untrusted := renderedObject(t, rendered, "NetworkPolicy", "build-untrusted-egress")
			if untrusted == nil {
				t.Fatal("no NetworkPolicy build-untrusted-egress")
			}
			if got := dig(untrusted, "spec", "podSelector", "matchLabels", buildisolation.TrustLabelKey); got != buildisolation.TrustUntrusted {
				t.Errorf("build-untrusted-egress selects %s=%v, want %s", buildisolation.TrustLabelKey, got, buildisolation.TrustUntrusted)
			}
			if !slices.Contains(asSlice(dig(untrusted, "spec", "policyTypes")), any("Egress")) {
				t.Error("build-untrusted-egress does not restrict egress")
			}
			if !reachesDNS(asSlice(dig(untrusted, "spec", "egress"))) {
				t.Error("tenant code reaches no DNS server: every name lookup of a build fails")
			}
			var registry []string
			for _, rule := range asSlice(dig(untrusted, "spec", "egress")) {
				for _, peer := range asSlice(dig(rule, "to")) {
					cidr, _ := dig(peer, "ipBlock", "cidr").(string)
					if cidr == "0.0.0.0/0" {
						except := asSlice(dig(peer, "ipBlock", "except"))
						for _, private := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16", "127.0.0.0/8"} {
							if !slices.Contains(except, any(private)) {
								t.Errorf("the internet rule of tenant code reaches %s: the VPC, the pods, the Services or the instance metadata service", private)
							}
						}
						for _, port := range asSlice(dig(rule, "ports")) {
							if p := fmt.Sprint(dig(port, "port")); p != "80" && p != "443" {
								t.Errorf("the internet rule of tenant code opens port %s, want 80 and 443 only", p)
							}
						}
						continue
					}
					if cidr == "" && dig(peer, "namespaceSelector") == nil && dig(peer, "podSelector") == nil {
						t.Errorf("a rule of tenant code reaches %v", peer)
					}
					if cidr != "" {
						for _, port := range asSlice(dig(rule, "ports")) {
							if fmt.Sprint(dig(port, "port")) == tc.registryPort {
								registry = append(registry, cidr)
							}
						}
					}
				}
				if len(asSlice(dig(rule, "to"))) == 0 {
					t.Errorf("a rule of tenant code names no destination, so it reaches every address: %v", rule)
				}
			}
			for _, want := range tc.registry {
				if !slices.Contains(registry, want) {
					t.Errorf("tenant code does not reach the tenant registry at %s:%s, so the image push fails; rules reach %v", want, tc.registryPort, registry)
				}
			}
		})
	}
}

func TestTheBuildExecutorReportsAsItsOwnServiceAccount(t *testing.T) {
	values := helmfileValues(t, "build.helmfile.yaml.gotmpl", "staging", "argo-workflows", stagingOutputs...)
	// The pinned chart (argo-workflows 1.0.5) writes controller.workflowDefaults into the
	// controller's ConfigMap and reads no top-level workflowDefaults.
	if got := dig(values, "controller", "workflowDefaults", "spec", "executor", "serviceAccountName"); got != buildisolation.ExecutorServiceAccount {
		t.Errorf("controller.workflowDefaults.spec.executor.serviceAccountName = %v, want %s: Argo refuses a workflow without a token for its main containers unless the executor has its own", got, buildisolation.ExecutorServiceAccount)
	}
	if got := dig(values, "workflowDefaults"); got != nil {
		t.Errorf("a top-level workflowDefaults reaches no ConfigMap of the chart: %v", got)
	}

	rendered := helmfileTemplate(t, "build.helmfile.yaml.gotmpl", "staging", "build-identities", "infra/helm/build-identities", stagingOutputs...)
	for _, sa := range []string{buildisolation.ExecutorServiceAccount, buildisolation.UntrustedServiceAccount} {
		obj := renderedObject(t, rendered, "ServiceAccount", sa)
		if obj == nil {
			t.Errorf("no ServiceAccount %s", sa)
			continue
		}
		if dig(obj, "metadata", "namespace") != "argo" || dig(obj, "automountServiceAccountToken") != false {
			t.Errorf("ServiceAccount %s: namespace %v, automountServiceAccountToken %v, want argo and false", sa, dig(obj, "metadata", "namespace"), dig(obj, "automountServiceAccountToken"))
		}
		if dig(obj, "metadata", "annotations", "eks.amazonaws.com/role-arn") != nil {
			t.Errorf("ServiceAccount %s has an IAM role", sa)
		}
	}
	token := renderedObject(t, rendered, "Secret", buildisolation.ExecutorServiceAccount+".service-account-token")
	if dig(token, "type") != "kubernetes.io/service-account-token" || dig(token, "metadata", "annotations", "kubernetes.io/service-account.name") != buildisolation.ExecutorServiceAccount {
		t.Errorf("Argo mounts the executor's token from Secret %s.service-account-token, which renders as %v", buildisolation.ExecutorServiceAccount, token)
	}
	role := renderedObject(t, rendered, "Role", buildisolation.ExecutorServiceAccount)
	rules := asSlice(dig(role, "rules"))
	if len(rules) != 1 || fmt.Sprint(dig(rules[0], "resources")) != "[workflowtaskresults]" || fmt.Sprint(dig(rules[0], "verbs")) != "[create patch]" {
		t.Errorf("the executor's Role grants %v, want create and patch on workflowtaskresults only", rules)
	}
	for _, binding := range renderedObjectsOfKind(t, rendered, "RoleBinding") {
		for _, s := range asSlice(dig(binding, "subjects")) {
			if dig(s, "name") == buildisolation.UntrustedServiceAccount {
				t.Errorf("RoleBinding %v grants %s, which runs tenant code, a Role", dig(binding, "metadata", "name"), buildisolation.UntrustedServiceAccount)
			}
		}
	}
}

func TestTheBuildPoolNodesGetTheImageStepProfile(t *testing.T) {
	rendered := helmfileTemplate(t, "build.helmfile.yaml.gotmpl", "staging", "build-node-profiles", "infra/helm/build-node-profiles", stagingOutputs...)
	ds := renderedObject(t, rendered, "DaemonSet", "build-node-profiles")
	if ds == nil {
		t.Fatal("no DaemonSet build-node-profiles")
	}
	spec := dig(ds, "spec", "template", "spec")
	if got := dig(spec, "nodeSelector", buildisolation.PoolLabelKey); got != buildisolation.PoolUntrusted {
		t.Errorf("build-node-profiles selects %s=%v, want %s", buildisolation.PoolLabelKey, got, buildisolation.PoolUntrusted)
	}
	if !buildPoolToleration(t, "build-node-profiles", dig(spec, "tolerations")) {
		t.Error("build-node-profiles does not tolerate the build pool's taint, so no node of the pool gets the profile")
	}
	dir, file := path.Split(buildisolation.BuildKitSeccompProfile)
	wantDir := path.Join("/var/lib/kubelet/seccomp", dir)
	found := false
	for _, v := range asSlice(dig(spec, "volumes")) {
		if dig(v, "hostPath", "path") == wantDir {
			found = true
		}
	}
	if !found {
		t.Errorf("build-node-profiles writes to no hostPath %s, where kubelet looks for localhostProfile %s", wantDir, buildisolation.BuildKitSeccompProfile)
	}
	cm := renderedObject(t, rendered, "ConfigMap", "build-seccomp-profiles")
	if body, _ := dig(cm, "data", file).(string); !strings.Contains(body, `"defaultAction": "SCMP_ACT_ERRNO"`) {
		t.Errorf("ConfigMap build-seccomp-profiles carries no profile %s", file)
	}
}

// On preprod the build pool is the build cluster's Karpenter pool: the NodePool writes the pool's
// label and taint on every node it starts, the ones the build steps select and tolerate.
func TestThePreprodBuildPoolNodesCarryTheBuildPoolTaint(t *testing.T) {
	rendered := helmfileTemplate(t, "build.helmfile.yaml.gotmpl", "preprod", "karpenter-nodes", "infra/helm/karpenter-nodes", preprodOutputs...)
	pools := renderedObjectsOfKind(t, rendered, "NodePool")
	if len(pools) == 0 {
		t.Fatal("the build cluster renders no NodePool")
	}
	for _, pool := range pools {
		name := dig(pool, "metadata", "name")
		if got := dig(pool, "spec", "template", "metadata", "labels", buildisolation.PoolLabelKey); got != buildisolation.PoolUntrusted {
			t.Errorf("NodePool %v labels its nodes %s=%v, want %s", name, buildisolation.PoolLabelKey, got, buildisolation.PoolUntrusted)
		}
		tainted := false
		for _, taint := range asSlice(dig(pool, "spec", "template", "spec", "taints")) {
			if dig(taint, "key") == buildisolation.PoolTaintKey && dig(taint, "value") == buildisolation.PoolUntrusted && dig(taint, "effect") == "NoSchedule" {
				tainted = true
			}
		}
		if !tainted {
			t.Errorf("NodePool %v does not taint its nodes %s=%s:NoSchedule, so the platform lands beside tenant code: %v", name, buildisolation.PoolTaintKey, buildisolation.PoolUntrusted, dig(pool, "spec", "template", "spec", "taints"))
		}
	}
}

// reachesDNS reports whether a rule lets a pod reach the cluster's DNS on port 53, UDP and TCP.
func reachesDNS(rules []any) bool {
	for _, rule := range rules {
		toDNS := false
		for _, peer := range asSlice(dig(rule, "to")) {
			if dig(peer, "podSelector", "matchLabels", "k8s-app") == "kube-dns" {
				toDNS = true
			}
		}
		protocols := map[any]bool{}
		for _, port := range asSlice(dig(rule, "ports")) {
			if fmt.Sprint(dig(port, "port")) == "53" {
				protocols[dig(port, "protocol")] = true
			}
		}
		if toDNS && protocols["UDP"] && protocols["TCP"] {
			return true
		}
	}
	return false
}

// The Argo wait container of a tenant step reports its result to the Kubernetes API with the
// executor's token. Policies match the address after the Service is translated, so the rule
// names the API servers. helm template reads no cluster, so the addresses are given here.
func TestTenantCodeReachesTheKubernetesAPIServersItIsGiven(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte("networkPolicy:\n  kubernetesAPI:\n    addresses: [10.40.255.224, 10.40.255.225]\n    port: 6443\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rendered := renderChart(t, filepath.Join(repoRoot(t), "charts/loop-runtime-build-cwts"), "loop-runtime-build-cwts", nil, values)
	for _, name := range []string{"build-untrusted-egress"} {
		policy := renderedObject(t, rendered, "NetworkPolicy", name)
		if policy == nil {
			t.Fatalf("no NetworkPolicy %s", name)
		}
		found := false
		for _, rule := range asSlice(dig(policy, "spec", "egress")) {
			var peers []string
			for _, peer := range asSlice(dig(rule, "to")) {
				if cidr, ok := dig(peer, "ipBlock", "cidr").(string); ok {
					peers = append(peers, cidr)
				}
			}
			ports := asSlice(dig(rule, "ports"))
			if slices.Equal(peers, []string{"10.40.255.224/32", "10.40.255.225/32"}) && len(ports) == 1 && fmt.Sprint(dig(ports[0], "port")) == "6443" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s has no rule to the API servers 10.40.255.224 and .225 on 6443 alone, so the executor cannot report: %v", name, dig(policy, "spec", "egress"))
		}
	}
}
