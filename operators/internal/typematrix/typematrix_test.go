// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package typematrix

import (
	"strings"
	"testing"
)

func TestReadGivesTheMatrixTheAPIWrote(t *testing.T) {
	m, err := Read()
	if err != nil {
		t.Fatal(err)
	}
	k, ok := m.Kind("apps", "Deployment")
	if !ok || k.Resource != "deployments" || k.Version != "v1" || !k.Namespaced {
		t.Errorf("Kind(apps, Deployment) = %+v, %v; want deployments, v1, namespaced", k, ok)
	}
	rendered := m.ContractsOf(OriginRenderer)
	found := false
	for _, c := range rendered {
		if c.Origin != OriginRenderer {
			t.Errorf("ContractsOf(renderer) holds %s from %s of origin %s", c.Kind, c.Producer, c.Origin)
		}
		found = found || (c.Group == "apps" && c.Kind == "Deployment" && c.Producer == "renderer")
	}
	if !found {
		t.Errorf("ContractsOf(renderer) = %+v; want the renderer's Deployment among them", rendered)
	}
	for _, c := range m.ContractsOf(OriginPlatformController) {
		if c.Group == "" && c.Kind == "ConfigMap" {
			return
		}
	}
	t.Error("ContractsOf(platform-controller) holds no ConfigMap; the environment controller writes the ConfigMaps of a namespace")
}

func TestReadRefusesWhatItCannotRead(t *testing.T) {
	saved := typeMatrixJSON
	t.Cleanup(func() { typeMatrixJSON = saved })
	for _, tc := range []struct{ name, file, want string }{
		{"a field this package does not know", `{"kinds":[{"group":"","kind":"Pod","resource":"pods","version":"v1","namespaced":true}],"contracts":[{"group":"","kind":"Pod","producer":"kubernetes","origin":"derived","apply":"none","deletion":"by-owner","health":"not-checked","later":true}]}`, "unknown field"},
		{"a contract of an unregistered kind", `{"kinds":[{"group":"","kind":"Pod","resource":"pods","version":"v1","namespaced":true}],"contracts":[{"group":"","kind":"Secret","producer":"kubernetes","origin":"derived","apply":"none","deletion":"by-owner","health":"not-checked"}]}`, "does not register"},
		{"an access to an unregistered resource", `{"kinds":[{"group":"","kind":"Pod","resource":"pods","version":"v1","namespaced":true}],"contracts":[{"group":"","kind":"Pod","producer":"kubernetes","origin":"derived","apply":"none","deletion":"by-owner","health":"not-checked"}],"operatorAccess":[{"group":"","resource":"secrets","verbs":["get"]}]}`, "does not register"},
		{"no contract", `{"kinds":[{"group":"","kind":"Pod","resource":"pods","version":"v1","namespaced":true}],"contracts":[]}`, "want both"},
	} {
		typeMatrixJSON = []byte(tc.file)
		if _, err := Read(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Read() = %v; want an error with %q", tc.name, err, tc.want)
		}
	}
}
