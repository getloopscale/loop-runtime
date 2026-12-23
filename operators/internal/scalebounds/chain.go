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
// A name squatted before KEDA creates the HPA does not widen what the replicas may become: the
// bounds of the ScaledObject still hold every write.

// hpaPrefix is the prefix of the name KEDA 2.16 gives the HPA of a ScaledObject that does not
// name it (controllers/keda/hpa.go, getDefaultHpaName).
const hpaPrefix = "keda-hpa-"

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
	Controller *bool  `json:"controller"`
}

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
func decideChain(req *admissionv1.AdmissionRequest, hpa bool) string {
	if req.SubResource != "" || (req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) {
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
		if a := obj.Spec.Advanced; a != nil && a.HorizontalPodAutoscalerConfig != nil && a.HorizontalPodAutoscalerConfig.Name != "" {
			return fmt.Sprintf("ScaledObject %s/%s names its HPA %s; its HPA keeps KEDA's name %s", req.Namespace, name, a.HorizontalPodAutoscalerConfig.Name, HPAName(target.Name))
		}
		return ""
	}
	if name != HPAName(target.Name) {
		return fmt.Sprintf("HPA %s/%s targets deployment %s, whose only HPA is %s, derived from ScaledObject %s", req.Namespace, name, target.Name, HPAName(target.Name), ScaledObjectName(target.Name))
	}
	for _, o := range obj.Metadata.OwnerReferences {
		if o.Controller != nil && *o.Controller && o.Kind == ScaledObjectGVK.Kind &&
			o.APIVersion == ScaledObjectGVK.GroupVersion().String() && o.Name == ScaledObjectName(target.Name) {
			return ""
		}
	}
	return fmt.Sprintf("HPA %s/%s is not controlled by ScaledObject %s, the only controller of deployment %s", req.Namespace, name, ScaledObjectName(target.Name), target.Name)
}
