// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"errors"
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
)

func desiredObject(gvk schema.GroupVersionKind, spec map[string]any, modalities ...objectcontract.Modality) Desired {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace("env")
	u.SetName("web")
	if spec != nil {
		u.Object["spec"] = spec
	}
	return Desired{Object: u, Modalities: modalities}
}

var (
	gvkDeploymentTest = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	gvkTraefikSvcTest = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "TraefikService"}
)

// Codex on #1074: the matrix of #1067 was not applied by the engine. Every desired object is
// checked against it before the first write: who may write the kind, which fields each
// modality lets the operator declare, and which it writes on CREATE only.
func TestDesiredObjectsAreCheckedAgainstTheTypeMatrix(t *testing.T) {
	selector := map[string]any{"selector": map[string]any{"app": "web"}, "ports": []any{}}
	weighted := map[string]any{"weighted": map[string]any{"services": []any{}}}
	cases := []struct {
		name       string
		d          Desired
		err        error
		createOnly string
		mode       Mode
	}{
		{"platform ConfigMap", desiredObject(gvkConfigMapTest, nil), ErrNotWritable, "", 0},
		{"ExternalSecret of the secret sync", desiredObject(schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "ExternalSecret"}, nil), ErrNotWritable, "", 0},
		{"kind outside the matrix", desiredObject(schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Thing"}, nil), ErrContractViolation, "", 0},
		{"version the matrix does not serve", desiredObject(schema.GroupVersionKind{Group: "apps", Version: "v1beta1", Kind: "Deployment"}, nil), ErrContractViolation, "", 0},
		{"workload without a scaling modality", desiredObject(gvkDeploymentTest, map[string]any{"replicas": int64(2)}), ErrContractViolation, "", 0},
		{"workload with two scaling modalities", desiredObject(gvkDeploymentTest, map[string]any{"replicas": int64(2)}, objectcontract.ScalingManual, objectcontract.ScalingAutoscaled), ErrContractViolation, "", 0},
		{"autoscaled workload declaring replicas", desiredObject(gvkDeploymentTest, map[string]any{"replicas": int64(2)}, objectcontract.ScalingAutoscaled), ErrContractViolation, "", 0},
		{"handoff workload declaring replicas", desiredObject(gvkDeploymentTest, map[string]any{"replicas": int64(2)}, objectcontract.ScalingHandoff), ErrContractViolation, "", 0},
		{"manual workload without replicas", desiredObject(gvkDeploymentTest, map[string]any{}, objectcontract.ScalingManual), ErrContractViolation, "", 0},
		{"manual workload", desiredObject(gvkDeploymentTest, map[string]any{"replicas": int64(2)}, objectcontract.ScalingManual), nil, "", ModeApply},
		{"autoscaled workload", desiredObject(gvkDeploymentTest, map[string]any{}, objectcontract.ScalingAutoscaled), nil, "", ModeApply},
		{"Service without a delivery modality", desiredObject(gvkServiceTest, selector), ErrContractViolation, "", 0},
		{"direct Service without a selector", desiredObject(gvkServiceTest, map[string]any{}, objectcontract.DeliveryDirect), ErrContractViolation, "", 0},
		{"direct Service", desiredObject(gvkServiceTest, selector, objectcontract.DeliveryDirect), nil, "", ModeApply},
		{"canary Service", desiredObject(gvkServiceTest, selector, objectcontract.DeliveryCanary), nil, "[[spec selector]]", ModeApply},
		{"canary TraefikService", desiredObject(gvkTraefikSvcTest, weighted, objectcontract.DeliveryCanary), nil, "[[spec weighted services]]", ModeApply},
		{"canary TraefikService without its bootstrap list", desiredObject(gvkTraefikSvcTest, map[string]any{}, objectcontract.DeliveryCanary), ErrContractViolation, "", 0},
		{"Job", desiredObject(schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"}, map[string]any{}), nil, "", ModeCreateOnly},
	}
	for _, c := range cases {
		p, err := planFor(c.d)
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("%s: err = %v, want %v", c.name, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := fmt.Sprint(p.createOnly); c.createOnly != "" && got != c.createOnly || c.createOnly == "" && len(p.createOnly) != 0 {
			t.Errorf("%s: create-only paths %s, want %q", c.name, got, c.createOnly)
		}
		if p.mode != c.mode {
			t.Errorf("%s: mode %d, want %d", c.name, p.mode, c.mode)
		}
	}
}

func managed(manager string, op metav1.ManagedFieldsOperationType, raw string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, APIVersion: "v1", FieldsType: "FieldsV1",
		FieldsV1: &metav1.FieldsV1{Raw: []byte(raw)}}
}

// Codex on #1074: the no-op check compared content without managedFields, so a change of
// ownership alone (the operator's apply entry owning more or less than it should) read as
// nothing to do.
func TestOwnershipChangeIsNotANoOp(t *testing.T) {
	live, dry := service(), service()
	live.SetManagedFields([]metav1.ManagedFieldsEntry{managed(ManagerDeclarative, metav1.ManagedFieldsOperationApply, `{"f:spec":{"f:ports":{}}}`)})
	dry.SetManagedFields([]metav1.ManagedFieldsEntry{managed(ManagerDeclarative, metav1.ManagedFieldsOperationApply, `{"f:spec":{"f:ports":{},"f:selector":{}}}`)})
	same, err := sameOwnedFields(dry, live, ManagerDeclarative)
	if err != nil {
		t.Fatal(err)
	}
	if same {
		t.Error("the operator owning spec.selector after the apply and not before compared equal")
	}
	live.SetManagedFields(dry.GetManagedFields())
	if same, _ := sameOwnedFields(dry, live, ManagerDeclarative); !same {
		t.Error("identical ownership compared different")
	}
	// An Update entry of the same manager is not its apply ownership.
	live.SetManagedFields([]metav1.ManagedFieldsEntry{managed(ManagerDeclarative, metav1.ManagedFieldsOperationUpdate, `{"f:spec":{"f:ports":{},"f:selector":{}}}`)})
	if same, _ := sameOwnedFields(dry, live, ManagerDeclarative); same {
		t.Error("an Update entry counted as apply ownership")
	}
}

func TestOwnersOfReadsTheManagedFieldsOfOneField(t *testing.T) {
	obj := service()
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		managed(ManagerDeclarative, metav1.ManagedFieldsOperationApply, `{"f:spec":{"f:replicas":{},"f:template":{}}}`),
		managed(ManagerScaleHandoff, metav1.ManagedFieldsOperationApply, `{"f:spec":{"f:replicas":{}}}`),
		managed("kube-controller-manager", metav1.ManagedFieldsOperationUpdate, `{"f:status":{"f:replicas":{}}}`),
	})
	owners, err := ownersOf(obj, pathReplicas)
	if err != nil {
		t.Fatal(err)
	}
	if want := "[" + ManagerDeclarative + "/Apply " + ManagerScaleHandoff + "/Apply]"; fmt.Sprint(owners) != want {
		t.Errorf("owners of spec.replicas %v, want %s", owners, want)
	}
	if err := requireOwners(obj, []string{ManagerScaleHandoff + "/Apply"}, []string{ManagerDeclarative + "/Apply"}); !errors.Is(err, ErrNotOwner) {
		t.Errorf("err = %v, want ErrNotOwner while the declarative manager still owns the field", err)
	}
}
