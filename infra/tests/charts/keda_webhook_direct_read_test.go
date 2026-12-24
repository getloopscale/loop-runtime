// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"slices"
	"testing"
)

// directReads are the objects KEDA 2.21.2's ScaledObject webhook reads from the API server
// when its cache misses them (getFromCacheOrDirect): the HPA a ScaledObject would own, which a
// new ScaledObject always misses, and its Deployment or StatefulSet target.
var directReads = []struct{ group, resource string }{
	{"autoscaling", "horizontalpodautoscalers"},
	{"apps", "deployments"},
	{"apps", "statefulsets"},
}

// KEDA's admission webhook reads the target of a ScaledObject from its informer cache, and
// denies the CREATE with "not found" when the cache has not seen a Deployment created a
// moment before, as an Argo CD sync creates them (#1349). --cache-miss-to-direct-client makes it
// ask the API server on a miss. In every environment the cells' keda release passes the flag,
// and grants the webhook's ServiceAccount get on each object it reads directly: without get on
// HPAs it denies every new ScaledObject (kedacore/keda#8386).
func TestKEDAWebhookReadsTheAPIServerOnACacheMiss(t *testing.T) {
	const want = "--cache-miss-to-direct-client=true"
	const helmfile = "cell.helmfile.yaml.gotmpl"
	judged := map[string]bool{}
	for _, env := range helmfileEnvironments(t) {
		extraEnv := uniqueEnvOutputs(env)
		installed := slices.ContainsFunc(listReleases(t, helmfile, env, extraEnv), func(r listedRelease) bool {
			return r.Name == "keda" && r.Installed
		})
		if !installed {
			continue
		}
		judged[env] = true
		t.Run(env, func(t *testing.T) {
			out := renderThirdPartyRelease(t, helmfile, env, "keda", extraEnv...)
			var args []any
			account := ""
			for _, d := range renderedObjectsOfKind(t, out, "Deployment") {
				if dig(d, "metadata", "name") != "keda-admission-webhooks" {
					continue
				}
				account, _ = dig(d, "spec", "template", "spec", "serviceAccountName").(string)
				containers, _ := dig(d, "spec", "template", "spec", "containers").([]any)
				for _, c := range containers {
					if m, ok := c.(map[string]any); ok && m["name"] == "keda-admission-webhooks" {
						args, _ = m["args"].([]any)
					}
				}
			}
			if account == "" {
				t.Fatal("the keda release renders no keda-admission-webhooks Deployment with a ServiceAccount")
			}
			if !slices.Contains(args, any(want)) {
				t.Errorf("the keda admission webhook runs with %v, want %s among them", args, want)
			}

			for _, read := range directReads {
				if !clusterGrants(t, out, "keda", account, read.group, read.resource, "get") {
					t.Errorf("ServiceAccount keda/%s may not get %s.%s, which the webhook reads directly on a cache miss", account, read.resource, read.group)
				}
			}
		})
	}
	for _, env := range []string{"staging", "preprod", "prod"} {
		if !judged[env] {
			t.Errorf("the cell helmfile installs no keda release in %s, so this test judged nothing there", env)
		}
	}
}

// clusterGrants reports whether a ClusterRoleBinding in rendered binds the ServiceAccount
// namespace/name to a ClusterRole in rendered whose rules allow verb on group/resource.
func clusterGrants(t *testing.T, rendered, namespace, name, group, resource, verb string) bool {
	t.Helper()
	roles := map[string][]any{}
	for _, r := range renderedObjectsOfKind(t, rendered, "ClusterRole") {
		rules, _ := r["rules"].([]any)
		roles[fmt.Sprint(dig(r, "metadata", "name"))] = rules
	}
	for _, b := range renderedObjectsOfKind(t, rendered, "ClusterRoleBinding") {
		if dig(b, "roleRef", "kind") != "ClusterRole" {
			continue
		}
		subjects, _ := b["subjects"].([]any)
		bound := slices.ContainsFunc(subjects, func(s any) bool {
			m, _ := s.(map[string]any)
			return m["kind"] == "ServiceAccount" && m["name"] == name && m["namespace"] == namespace
		})
		if !bound {
			continue
		}
		for _, rule := range roles[fmt.Sprint(dig(b, "roleRef", "name"))] {
			m, _ := rule.(map[string]any)
			if listHas(m["apiGroups"], group) && listHas(m["resources"], resource) && listHas(m["verbs"], verb) {
				return true
			}
		}
	}
	return false
}

func listHas(list any, value string) bool {
	items, _ := list.([]any)
	return slices.ContainsFunc(items, func(item any) bool { return item == value || item == "*" })
}
