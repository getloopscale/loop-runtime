// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds

import (
	"encoding/json"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
)

// One chain scales a workload: its canonical ScaledObject and the HPA KEDA derives from it.
// A mode change is a new configuration of that ScaledObject, never another controller. The
// guard keeps the chain single and its target fixed with names, which the API server keeps
// unique and immutable:
//
//   - a ScaledObject is named after the Deployment it targets (ScaledObjectName), so a second
//     one for the same Deployment, or one moved to another target, is refused;
//   - an HPA is named after the canonical ScaledObject of the Deployment it targets (HPAName)
//     and is controlled by it, as KEDA creates it; an HPA of its own, or one moved to another
//     target, is refused;
//   - a ScaledObject cannot name its HPA, so the derived HPA keeps KEDA's default name.
//
// An UPDATE that only takes owner references away from an HPA is admitted, so the garbage
// collector can release an HPA that has another owner when its ScaledObject goes. An HPA left
// without its controller that way, or one squatted under the derived name with a made-up
// owner UID, is still the only HPA of its workload, and does not widen what the replicas may
// become: the bounds of the ScaledObject hold every write, and without a ScaledObject the
// replicas do not move.
//
// The status of a ScaledObject is KEDA's alone, and the guard trusts it (see the threat model
// of #1071): KEDA reads its scale target and HPA name there.

// hpaPrefix is the prefix of the name KEDA 2.21.2 gives the HPA of a ScaledObject that does not
// name it (controllers/keda/hpa.go, getDefaultHpaName).
const hpaPrefix = "keda-hpa-"

// maxScaledObjectName is the longest ScaledObject name KEDA 2.21.2 can reconcile: it copies the
// name into a label value (controllers/keda/scaledobject_controller.go,
// ensureScaledObjectLabel), which holds 63 characters at most.
const maxScaledObjectName = 63

// HPAName is the name of the HPA KEDA derives from the canonical ScaledObject of the workload
// named target.
func HPAName(target string) string { return hpaPrefix + ScaledObjectName(target) }

// scaleTarget is the scaleTargetRef of a ScaledObject or an HPA.
type scaleTarget struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

// deployment is whether the reference names a Deployment of apps/v1; KEDA reads an empty
// apiVersion and kind as a Deployment.
func (t scaleTarget) deployment() bool {
	return (t.Kind == "" || t.Kind == "Deployment") && (t.APIVersion == "" || t.APIVersion == "apps/v1") && t.Name != ""
}

type ownerReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Controller *bool  `json:"controller"`
	// BlockOwnerDeletion makes the owner's foreground deletion wait for the HPA.
	BlockOwnerDeletion *bool `json:"blockOwnerDeletion"`
}

// controller is whether the reference is the controller reference.
func (o ownerReference) controller() bool { return o.Controller != nil && *o.Controller }

// chainObject is what the guard reads of a ScaledObject or an HPA.
type chainObject struct {
	Metadata struct {
		Name            string           `json:"name"`
		OwnerReferences []ownerReference `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		ScaleTargetRef scaleTarget `json:"scaleTargetRef"`
		Advanced       *struct {
			HorizontalPodAutoscalerConfig *struct {
				Name string `json:"name"`
			} `json:"horizontalPodAutoscalerConfig"`
		} `json:"advanced"`
	} `json:"spec"`
}

// decideChain answers a CREATE or UPDATE of a ScaledObject (hpa false) or an HPA (hpa true):
// the refusal's message, or "" to admit it. The stored object decides, a mutating webhook's
// changes included.
//
// The status of an HPA goes through the same rules: its strategy keeps the spec of the stored
// HPA but takes the metadata of the request, so an owner can change there. The registration
// sends only the status writes that change the owners (ownersChange).
func decideChain(req *admissionv1.AdmissionRequest, hpa bool) string {
	if (req.SubResource != "" && !(hpa && req.SubResource == "status")) || (req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) {
		return ""
	}
	kind := "ScaledObject"
	if hpa {
		kind = "HorizontalPodAutoscaler"
	}
	var obj chainObject
	if err := json.Unmarshal(req.Object.Raw, &obj); err != nil {
		return fmt.Sprintf("%s %s/%s is unreadable: %v", kind, req.Namespace, req.Name, err)
	}
	name, target := obj.Metadata.Name, obj.Spec.ScaleTargetRef
	if !target.deployment() {
		return fmt.Sprintf("%s %s/%s targets %s %s %q; only a Deployment of apps/v1 is scaled", kind, req.Namespace, name, target.APIVersion, target.Kind, target.Name)
	}
	if !hpa {
		if name != ScaledObjectName(target.Name) {
			return fmt.Sprintf("ScaledObject %s/%s targets deployment %s, whose only ScaledObject is %s", req.Namespace, name, target.Name, ScaledObjectName(target.Name))
		}
		if len(name) > maxScaledObjectName {
			return fmt.Sprintf("ScaledObject %s/%s has a name of %d characters; KEDA reconciles at most %d, so deployment %s needs a shorter name", req.Namespace, name, len(name), maxScaledObjectName, target.Name)
		}
		if a := obj.Spec.Advanced; a != nil && a.HorizontalPodAutoscalerConfig != nil && a.HorizontalPodAutoscalerConfig.Name != "" {
			return fmt.Sprintf("ScaledObject %s/%s names its HPA %s; its HPA keeps KEDA's name %s", req.Namespace, name, a.HorizontalPodAutoscalerConfig.Name, HPAName(target.Name))
		}
		return ""
	}
	if name != HPAName(target.Name) {
		return fmt.Sprintf("HPA %s/%s targets deployment %s, whose only HPA is %s, derived from ScaledObject %s", req.Namespace, name, target.Name, HPAName(target.Name), ScaledObjectName(target.Name))
	}
	if req.Operation == admissionv1.Update {
		var old chainObject
		if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
			return fmt.Sprintf("HPA %s/%s: the stored object is unreadable: %v", req.Namespace, name, err)
		}
		if ownersRemovedOnly(old.Metadata.OwnerReferences, obj.Metadata.OwnerReferences) {
			return ""
		}
	}
	for _, o := range obj.Metadata.OwnerReferences {
		if o.controller() && o.Kind == ScaledObjectGVK.Kind &&
			o.APIVersion == ScaledObjectGVK.GroupVersion().String() && o.Name == ScaledObjectName(target.Name) {
			return ""
		}
	}
	return fmt.Sprintf("HPA %s/%s is not controlled by ScaledObject %s, the only controller of deployment %s", req.Namespace, name, ScaledObjectName(target.Name), target.Name)
}

// ownersRemovedOnly is whether every owner reference in after was already in before, the same
// owner the same way, blocking its deletion no more than before: an UPDATE that adds none and
// changes none, except that the garbage collector turns blockOwnerDeletion off to break a
// cycle of blocking owners.
func ownersRemovedOnly(before, after []ownerReference) bool {
	for _, a := range after {
		found := false
		for _, b := range before {
			if a.UID == b.UID && a.APIVersion == b.APIVersion && a.Kind == b.Kind && a.Name == b.Name && a.controller() == b.controller() &&
				(!blocks(a) || blocks(b)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// blocks is whether the reference blocks the owner's foreground deletion.
func blocks(o ownerReference) bool { return o.BlockOwnerDeletion != nil && *o.BlockOwnerDeletion }

// ownersChange is the match condition of the chain webhook: every write of a main resource,
// and only the status writes that change the owner references, which the HPA controller's
// frequent status writes never do.
// A request without a subresource leaves the field out.
const ownersChange = "!has(request.subResource) || request.subResource == '' || " +
	"(has(object.metadata.ownerReferences) ? object.metadata.ownerReferences : []) != " +
	"(has(oldObject.metadata.ownerReferences) ? oldObject.metadata.ownerReferences : [])"
