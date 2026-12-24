// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// cellOperatorSubject is the only subject the cell's charts let write an ownership root.
const cellOperatorSubject = "ServiceAccount loop-runtime-system/loop-runtime-delivery-operator"

// The release effects adopt an ownership root found without its UID on record when its spec
// is the revision's (operators/internal/releaseapply). That holds only if nobody but the cell
// operator writes roots. The admission policy loop-runtime-ownership-roots refuses everyone
// else's writes, kube-system's CREATEs included (deliveryadmission tests). Here, RBAC: no
// role a cell installs lets another subject create, update or patch an ownership root, and
// no installed role grants it by aggregation.
func TestOnlyTheCellOperatorMayWriteOwnershipRoots(t *testing.T) {
	const helmfile = "cell.helmfile.yaml.gotmpl"
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			extraEnv := append(slices.Concat(helmfileBuildEnv, outputs), "LOOP_RUNTIME_CELL_CONTEXT=cell-0")
			repos := upstreamRepositories(t, helmfile, env, extraEnv)
			var rendered []string
			for _, r := range listReleases(t, helmfile, env, extraEnv) {
				if !r.Installed {
					continue
				}
				if !isLocalChart(r.Chart) && isOurPrivateChart(repos[strings.SplitN(r.Chart, "/", 2)[0]].URL) {
					// Our private charts render nowhere but the registry; the admission
					// policy refuses their service accounts' writes of roots.
					t.Logf("%s: %s installs %s from our private registry, not rendered", env, r.Name, r.Chart)
					continue
				}
				if isLocalChart(r.Chart) && len(remoteDependencies(t, localChartDir(t, r.Chart))) == 0 {
					local, err := filepath.Rel(repoRoot(t), localChartDir(t, r.Chart))
					if err != nil {
						t.Fatal(err)
					}
					rendered = append(rendered, helmfileTemplate(t, helmfile, env, r.Name, local, extraEnv...))
				} else {
					rendered = append(rendered, renderThirdPartyRelease(t, helmfile, env, r.Name, extraEnv...))
				}
			}
			writers := ownershipRootWriters(t, rendered)
			if !slices.Contains(writers, cellOperatorSubject) {
				t.Fatalf("no subject but %v may write an ownership root, want %s among them: the render reads no grant", writers, cellOperatorSubject)
			}
			for _, w := range writers {
				if w != cellOperatorSubject {
					t.Errorf("%s may create, update or patch an ownership root, want only %s", w, cellOperatorSubject)
				}
			}
		})
	}
}

// ownershipRootWriters returns the subjects the rendered bindings give create, update or
// patch on ownershiproots, and "aggregated by <role>" for a role that grants it to a role
// that aggregates it.
func ownershipRootWriters(t *testing.T, rendered []string) []string {
	t.Helper()
	writing := map[string]bool{} // "ClusterRole name" or "Role namespace/name"
	var writers []string
	for _, out := range rendered {
		for _, kind := range []string{"ClusterRole", "Role"} {
			for _, role := range renderedObjectsOfKind(t, out, kind) {
				if !grantsRootWrites(dig(role, "rules")) {
					continue
				}
				writing[roleKey(kind, role)] = true
				if labels, ok := dig(role, "metadata", "labels").(map[string]any); ok {
					for key := range labels {
						if strings.Contains(key, "aggregate-to-") {
							writers = append(writers, fmt.Sprintf("aggregated by %s (label %s)", roleKey(kind, role), key))
						}
					}
				}
			}
		}
	}
	for _, out := range rendered {
		for _, kind := range []string{"ClusterRoleBinding", "RoleBinding"} {
			for _, b := range renderedObjectsOfKind(t, out, kind) {
				refKind, _ := dig(b, "roleRef", "kind").(string)
				refName, _ := dig(b, "roleRef", "name").(string)
				key := "ClusterRole " + refName
				if refKind == "Role" {
					key = fmt.Sprintf("Role %v/%s", dig(b, "metadata", "namespace"), refName)
				}
				if !writing[key] && !(refKind == "ClusterRole" && refName == "cluster-admin") {
					continue
				}
				subjects, _ := dig(b, "subjects").([]any)
				for i := range subjects {
					writers = append(writers, fmt.Sprintf("%v %v/%v", dig(subjects, i, "kind"), dig(subjects, i, "namespace"), dig(subjects, i, "name")))
				}
			}
		}
	}
	slices.Sort(writers)
	return slices.Compact(writers)
}

func roleKey(kind string, role map[string]any) string {
	if kind == "Role" {
		return fmt.Sprintf("Role %v/%v", dig(role, "metadata", "namespace"), dig(role, "metadata", "name"))
	}
	return fmt.Sprintf("ClusterRole %v", dig(role, "metadata", "name"))
}

// grantsRootWrites reports whether a role's rules grant create, update or patch on
// ownershiproots, wildcards included.
func grantsRootWrites(rules any) bool {
	list, _ := rules.([]any)
	for i := range list {
		groups := stringList(dig(list, i, "apiGroups"))
		resources := stringList(dig(list, i, "resources"))
		verbs := stringList(dig(list, i, "verbs"))
		if (slices.Contains(groups, "runtime.getloopscale.com") || slices.Contains(groups, "*")) &&
			(slices.Contains(resources, "ownershiproots") || slices.Contains(resources, "*")) &&
			slices.ContainsFunc(verbs, func(v string) bool { return v == "*" || v == "create" || v == "update" || v == "patch" }) {
			return true
		}
	}
	return false
}
