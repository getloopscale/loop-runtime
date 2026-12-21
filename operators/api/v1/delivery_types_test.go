// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package v1

import (
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func registrationFixture() *EnvironmentRegistration {
	return &EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-production", Namespace: "loop-runtime-system"},
		Spec: EnvironmentRegistrationSpec{
			Identity: EnvironmentIdentity{TenantUID: "0a000000-0000-4000-8000-000000000001", ProjectUID: "0b000000-0000-4000-8000-000000000001", EnvironmentUID: "0c000000-0000-4000-8000-000000000001"},
			CellID:   "cell-0",
			Epoch:    3,
			Namespaces: []AuthorizedNamespace{
				{Name: "shop-production", UID: "uid-app", Role: NamespaceRoleApp},
				{Name: "shop-production-run", UID: "uid-run", Role: NamespaceRoleRun},
			},
			Hosts:            []string{"api.example.org"},
			ExecutionProfile: ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "loop-runtime-tenant-pro"},
			Limits: EnvironmentLimits{
				MaxReplicas:               5,
				ContainerCPU:              resource.MustParse("2"),
				ContainerMemory:           resource.MustParse("2Gi"),
				ContainerEphemeralStorage: resource.MustParse("1Gi"),
			},
			References: AuthorizedReferences{Secrets: []string{"shop-api-tls"}},
		},
	}
}

// Each authorized namespace gets the registration's whole contract, pinned to
// that namespace's UID and role.
func TestRegistrationProjectsItsContractIntoEachNamespace(t *testing.T) {
	reg := registrationFixture()
	for _, ns := range reg.Spec.Namespaces {
		p, err := reg.ParameterFor(ns.Name)
		if err != nil {
			t.Fatalf("%s: %v", ns.Name, err)
		}
		if p.Name != CellEnvironmentParameterName || p.Namespace != ns.Name {
			t.Errorf("%s: parameter %s/%s, want %s/%s", ns.Name, p.Namespace, p.Name, ns.Name, CellEnvironmentParameterName)
		}
		want := CellEnvironmentSpec{
			Identity: reg.Spec.Identity, CellID: reg.Spec.CellID, Epoch: reg.Spec.Epoch,
			NamespaceUID: ns.UID, Role: ns.Role, Hosts: reg.Spec.Hosts,
			ExecutionProfile: reg.Spec.ExecutionProfile, Limits: reg.Spec.Limits, References: reg.Spec.References,
		}
		if !reflect.DeepEqual(p.Spec, want) {
			t.Errorf("%s: parameter spec\n%+v\nwant\n%+v", ns.Name, p.Spec, want)
		}
	}
}

// A namespace the registration does not name, and every namespace of a
// registration whose tombstone covers its epoch, get no parameter.
func TestRegistrationRefusesWhatItDoesNotAuthorize(t *testing.T) {
	reg := registrationFixture()
	if _, err := reg.ParameterFor("someone-else"); !errors.Is(err, ErrNamespaceNotAuthorized) {
		t.Errorf("unlisted namespace: %v, want ErrNamespaceNotAuthorized", err)
	}
	reg.Spec.Tombstone = &EnvironmentTombstone{DeletedUpToEpoch: reg.Spec.Epoch}
	if _, err := reg.ParameterFor("shop-production"); !errors.Is(err, ErrEnvironmentDeleted) {
		t.Errorf("tombstoned epoch: %v, want ErrEnvironmentDeleted", err)
	}
}
