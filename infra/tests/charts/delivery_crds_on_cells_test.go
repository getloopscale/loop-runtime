// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"sort"
	"testing"
)

// The cell delivery contract (#1066) lives on the cells: the tenant controller writes
// EnvironmentRegistration and CellEnvironment there, and the delivery agent writes
// EnvironmentRelease there; the cell operator keeps its OwnershipRoots and the
// ReleaseSnapshot copies it restores from there. Its admission policies take CellEnvironment as their
// parameter, so a cell needs those three CRDs before the policies install. Core keeps
// the CRDs of its own controllers and installs none of the delivery ones.
var deliveryCRDs = []string{
	"cellenvironments.runtime.getloopscale.com",
	"environmentregistrations.runtime.getloopscale.com",
	"environmentreleases.runtime.getloopscale.com",
	"ownershiproots.runtime.getloopscale.com",
	"releasesnapshots.runtime.getloopscale.com",
}

var coreCRDs = []string{
	"clustercredentials.runtime.getloopscale.com",
	"databaserestores.runtime.getloopscale.com",
	"environments.runtime.getloopscale.com",
	"exposedroutes.runtime.getloopscale.com",
	"gitrepositorybindings.runtime.getloopscale.com",
	"loopruntimeapplications.runtime.getloopscale.com",
	"platformbootstraps.runtime.getloopscale.com",
	"postgresparametergrants.runtime.getloopscale.com",
	"previewenvironments.runtime.getloopscale.com",
	"tenants.runtime.getloopscale.com",
}

func renderedCRDNames(t *testing.T, rendered string) []string {
	t.Helper()
	var names []string
	for _, crd := range renderedObjectsOfKind(t, rendered, "CustomResourceDefinition") {
		names = append(names, dig(crd, "metadata", "name").(string))
	}
	sort.Strings(names)
	return names
}

func TestCellsInstallTheDeliveryCRDsBeforeTheirPolicies(t *testing.T) {
	const (
		cellHelmfile = "cell.helmfile.yaml.gotmpl"
		coreHelmfile = "core.helmfile.yaml.gotmpl"
		release      = "loop-runtime-delivery-crds"
		crdsChart    = "charts/loop-runtime-crds"
	)
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			extraEnv := slices.Concat(helmfileBuildEnv, outputs)

			cell := renderedCRDNames(t, helmfileTemplate(t, cellHelmfile, env, release, crdsChart, extraEnv...))
			if !slices.Equal(cell, deliveryCRDs) {
				t.Errorf("cell release %s installs %v, want exactly %v", release, cell, deliveryCRDs)
			}
			needs := builtNeeds(t, cellHelmfile, env, extraEnv...)
			want := "loop-runtime-system/" + release
			if _, installed := needs[want]; !installed {
				t.Fatalf("%s does not list %s on the cells", env, want)
			}
			if !slices.Contains(needs["cosign-system/admission-policies"], want) {
				t.Errorf("admission-policies needs %v, want it to wait for %s", needs["cosign-system/admission-policies"], want)
			}

			core := renderedCRDNames(t, helmfileTemplate(t, coreHelmfile, env, "loop-runtime-crds", crdsChart, extraEnv...))
			if !slices.Equal(core, coreCRDs) {
				t.Errorf("core release loop-runtime-crds installs %v, want exactly %v", core, coreCRDs)
			}
		})
	}
}
