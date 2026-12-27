// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"slices"
	"testing"
)

// The cell operator writes what it renders and creates, reads what it checks, and is granted
// nothing on what a platform controller writes or a controller derives and it does not read.
func TestOperatorAccessIsTheLeastTheContractsNeed(t *testing.T) {
	access, err := OperatorAccess()
	if err != nil {
		t.Fatal(err)
	}
	got := map[schemaResource][]string{}
	for _, a := range access {
		if _, dup := got[schemaResource{a.Group, a.Resource}]; dup {
			t.Errorf("%s/%s appears twice", a.Group, a.Resource)
		}
		got[schemaResource{a.Group, a.Resource}] = a.Verbs
	}
	all := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	read := []string{"get", "list", "watch"}
	for _, want := range []struct {
		group, resource string
		verbs           []string
	}{
		{"apps", "deployments", all},
		{"", "services", all},
		{"traefik.io", "ingressroutes", all},
		// A run's Job is created once, then suspended or cancelled by an update.
		{"batch", "jobs", all},
		// The renderer applies the HPA of a server; KEDA derives the one of a ScaledObject.
		{"autoscaling", "horizontalpodautoscalers", all},
		// A promotion's AnalysisRun is created, never updated nor deleted by the operator.
		{"argoproj.io", "analysisruns", []string{"get", "list", "watch", "create"}},
		// The ExternalSecret of a pinned secret version is rendered; the secret sync's are not
		// the operator's, and the policy loop-runtime-cell-operator-writes holds what it writes.
		{"external-secrets.io", "externalsecrets", all},
		{"apps", "replicasets", read},
		{"", "pods", read},
		// Written by platform controllers, or derived and not read: no grant.
		{"", "configmaps", nil},
		{"networking.k8s.io", "networkpolicies", nil},
		{"", "secrets", nil},
		{"cert-manager.io", "certificaterequests", nil},
	} {
		if have := got[schemaResource{want.group, want.resource}]; !slices.Equal(have, want.verbs) {
			t.Errorf("%s/%s: verbs %v, want %v", want.group, want.resource, have, want.verbs)
		}
	}
}

// A contract the derivation cannot turn into verbs is an error, never an empty grant.
func TestOperatorAccessRefusesAContractItCannotGrant(t *testing.T) {
	for _, tc := range []struct {
		name     string
		contract ObjectContract
	}{
		{"a derived kind the operator applies", ObjectContract{Group: "", Kind: "Pod", Producer: ProducerKubernetes, Origin: OriginDerived, Apply: ApplyServerSide, Deletion: DeleteByOwner}},
		{"a rendered kind the operator never writes", ObjectContract{Group: "apps", Kind: "Deployment", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyNone, Deletion: DeleteBackground}},
		{"a platform controller's kind the operator deletes", ObjectContract{Group: "", Kind: "ConfigMap", Producer: ProducerEnvironmentController, Origin: OriginPlatformController, Apply: ApplyNone, Deletion: DeleteBackground}},
		{"an unknown deletion rule", ObjectContract{Group: "apps", Kind: "Deployment", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: ApplyServerSide, Deletion: "after-certificate"}},
		{"an unknown apply policy", ObjectContract{Group: "apps", Kind: "Deployment", Producer: ProducerRenderer, Origin: OriginRenderer, Apply: "replace", Deletion: DeleteBackground}},
	} {
		saved := objectContracts
		objectContracts = append(slices.Clone(saved), tc.contract)
		if _, err := OperatorAccess(); err == nil {
			t.Errorf("%s: OperatorAccess() = nil error, want one", tc.name)
		}
		objectContracts = saved
	}
}
