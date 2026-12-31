// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package scalebounds keeps a workload's replicas within the bounds of its canonical
// ScaledObject, with a pause as the bounds of its paused count.
//
// A workload of an environment is scaled by one canonical ScaledObject. KEDA and the HPA it
// derives write the workload's scale, each on a decision it made on an earlier read. The
// resourceVersion an attempt carries orders it after every write it read; it does not bind the
// decision to the configuration it was made under. The HPA controller retries a write that
// conflicts with a fresh read and the same desired count, and KEDA reads the scale right before
// it writes, on a decision it made earlier. So a write decided under an older configuration (a
// minimum raised by a mode change, or a pause) can be stored after it, whatever resourceVersion
// it carried.
//
// The admission webhook closes that gap with one rule for every writer, the operator
// included: it admits a Deployment created, or its replicas changed through the Deployment or
// its scale subresource, only within BoundsOf its canonical ScaledObject. While the ScaledObject
// is paused, the bounds are the paused count and the Deployment cannot be deleted. Before the
// ScaledObject exists, the replicas do not change at all. An attempt refused there drops its
// decision. An update admitted under an older configuration still carries the resourceVersion
// it read, so Chain.CertifyPause and Chain.CertifyFloor end those with a conditional write; a
// CREATE admitted before a pause finds the name taken, since the Deployment cannot be deleted
// during the pause.
package scalebounds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

const (
	// PausedReplicasAnnotation pauses a ScaledObject at its value (KEDA 2.21.2).
	PausedReplicasAnnotation = cellapi.PausedReplicasAnnotation
	// WebhookName is the name the admission webhook is registered under.
	WebhookName = "scale-bounds.runtime.getloopscale.com"
	// ChainWebhookName is the name the webhook of the chain (chain.go) is registered under.
	ChainWebhookName = "scale-chain.runtime.getloopscale.com"
	// scaledObjectSuffix makes the canonical ScaledObject's name from its target's, as the
	// renderer names it (api/internal/manifests/renderer_deployment.go).
	scaledObjectSuffix = "-scaledobject"

	maxReview = 8 << 20
)

// ScaledObjectGVK is the kind of the canonical ScaledObject.
var ScaledObjectGVK = schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"}

// ScaledObjectName is the name of the canonical ScaledObject of the workload named target.
func ScaledObjectName(target string) string { return target + scaledObjectSuffix }

// Admission keeps the replicas of the Deployments within the bounds of their canonical
// ScaledObject.
type Admission struct {
	// Reader reads the ScaledObject from the API server. A cached read can miss a pause the
	// operator applied a moment before, and admit a write the pause should refuse.
	Reader client.Reader
}

// Handler answers AdmissionReview v1 requests. It must be registered as Webhooks describes.
func (a Admission) Handler() (http.Handler, error) {
	if a.Reader == nil {
		return nil, errors.New("scalebounds: the webhook needs a reader of the API server")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxReview+1))
		if err != nil {
			http.Error(w, fmt.Sprintf("read the review: %v", err), http.StatusBadRequest)
			return
		}
		if len(body) > maxReview {
			http.Error(w, "the review is larger than 8 MiB", http.StatusRequestEntityTooLarge)
			return
		}
		review := &admissionv1.AdmissionReview{}
		if err := json.Unmarshal(body, review); err != nil || review.Request == nil {
			http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
			return
		}
		out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: a.Decide(r.Context(), review.Request)}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(out); err != nil {
			http.Error(w, fmt.Sprintf("encode the answer: %v", err), http.StatusInternalServerError)
		}
	}), nil
}

// Webhooks are the registrations of the handler at client: CREATE, UPDATE and DELETE of
// Deployments, and UPDATE of their scale subresource (a PATCH reaches admission as an
// UPDATE), in the namespaces of the environments. They fail closed: while the handler is down,
// no Deployment is created or deleted there and no replicas change.
func Webhooks(client admissionregistrationv1.WebhookClientConfig) []admissionregistrationv1.ValidatingWebhook {
	fail, none, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, int32(10)
	namespaced := admissionregistrationv1.NamespacedScope
	return []admissionregistrationv1.ValidatingWebhook{{
		Name: WebhookName, ClientConfig: client,
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete},
			Rule: admissionregistrationv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"*"},
				Resources: []string{"deployments", "deployments/scale"}, Scope: &namespaced},
		}},
		NamespaceSelector: environments(),
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	}, {
		// The chain: CREATE and UPDATE of ScaledObjects and HPAs (chain.go).
		Name: ChainWebhookName, ClientConfig: client,
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			Rule: admissionregistrationv1.Rule{APIGroups: []string{ScaledObjectGVK.Group}, APIVersions: []string{"*"},
				Resources: []string{"scaledobjects"}, Scope: &namespaced},
		}, {
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			Rule: admissionregistrationv1.Rule{APIGroups: []string{"autoscaling"}, APIVersions: []string{"*"},
				Resources: []string{"horizontalpodautoscalers", "horizontalpodautoscalers/status"}, Scope: &namespaced},
		}},
		MatchConditions:   []admissionregistrationv1.MatchCondition{{Name: "owners-change-on-status", Expression: ownersChange}},
		NamespaceSelector: environments(),
		FailurePolicy:     &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
	}}
}

// environments selects the namespaces of the environments.
func environments() *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: barrier.EnvironmentLabel, Operator: metav1.LabelSelectorOpExists}}}
}

// Decide answers one admission request.
func (a Admission) Decide(ctx context.Context, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	allow := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	deny := func(format string, args ...any) *admissionv1.AdmissionResponse {
		msg := WebhookName + ": " + fmt.Sprintf(format, args...)
		return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: false,
			Result: &metav1.Status{Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: msg}}
	}
	switch {
	case req.Resource.Group == ScaledObjectGVK.Group && req.Resource.Resource == "scaledobjects",
		req.Resource.Group == "autoscaling" && req.Resource.Resource == "horizontalpodautoscalers":
		if msg := decideChain(req, req.Resource.Group == "autoscaling"); msg != "" {
			return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: false,
				Result: &metav1.Status{Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: ChainWebhookName + ": " + msg}}
		}
		return allow
	case req.Resource.Group != "apps" || req.Resource.Resource != "deployments":
		return allow
	}
	if req.SubResource != "" && req.SubResource != "scale" {
		return allow
	}
	name := req.Name
	var after int32
	// moves is whether an UPDATE changes the replicas.
	moves := false
	switch req.Operation {
	case admissionv1.Create:
		// A Deployment created while its ScaledObject is paused, a recreated one included.
		// A mutating webhook may have renamed it: the stored name decides.
		n, err := replicas(req.Object.Raw)
		if err != nil {
			return deny("the replicas of deployment %s/%s are unreadable: %v", req.Namespace, req.Name, err)
		}
		if stored := objectName(req.Object.Raw); stored != "" {
			name = stored
		}
		after = n
	case admissionv1.Update:
		before, err := replicas(req.OldObject.Raw)
		if err != nil {
			return deny("the replicas of deployment %s/%s before the write are unreadable: %v", req.Namespace, req.Name, err)
		}
		if after, err = replicas(req.Object.Raw); err != nil {
			return deny("the replicas of deployment %s/%s are unreadable: %v", req.Namespace, req.Name, err)
		}
		moves = before != after
		// An update that removes the last finalizer of a Deployment being deleted deletes it.
		if !moves && !completesDeletion(req) {
			return allow
		}
	case admissionv1.Delete:
		if req.SubResource != "" {
			return allow
		}
		// A deletion of a collection names no object in its request, only in OldObject.
		if name = objectName(req.OldObject.Raw); name == "" {
			return deny("the deletion of a deployment in %s names no object", req.Namespace)
		}
	default:
		return allow
	}
	so, err := ScaledObjectOf(ctx, a.Reader, req.Namespace, name)
	if err != nil {
		return deny("cannot tell whether deployment %s/%s is paused: %v", req.Namespace, name, err)
	}
	if so == nil {
		// Every workload has its canonical ScaledObject: before it exists, nothing changes the
		// replicas the Deployment was created with.
		if moves {
			return deny("deployment %s/%s has no ScaledObject %s yet; its replicas change only under it", req.Namespace, name, ScaledObjectName(name))
		}
		return allow
	}
	b, ok, err := BoundsOf(so)
	if err != nil {
		return deny("cannot tell the replica bounds of deployment %s/%s: %v", req.Namespace, name, err)
	}
	if !ok {
		return allow
	}
	if req.Operation == admissionv1.Delete || completesDeletion(req) {
		// A CREATE admitted under an older configuration carries no resourceVersion, so no
		// certification ends it; it finds the name taken as long as the Deployment is there.
		return deny("deployment %s/%s is scaled by ScaledObject %s; delete the ScaledObject first", req.Namespace, name, ScaledObjectName(name))
	}
	if after < b.Min || after > b.Max {
		if b.Paused {
			return deny("deployment %s/%s is paused at %d replicas by ScaledObject %s; %d is refused",
				req.Namespace, name, b.Min, ScaledObjectName(name), after)
		}
		return deny("ScaledObject %s bounds the replicas of deployment %s/%s to %d..%d; %d is refused",
			ScaledObjectName(name), req.Namespace, name, b.Min, b.Max, after)
	}
	return allow
}

// Bounds are the replica counts a write may store under a canonical ScaledObject: Min..Max,
// both included. A paused ScaledObject bounds them to its paused count.
type Bounds struct {
	Min, Max int32
	Paused   bool
}

// KEDA 2.21.2's defaults: a missing minReplicaCount is 0 and a missing maxReplicaCount is 100
// (apis/keda/v1alpha1/scaledobject_types.go, defaultHPAMaxReplicas).
const kedaDefaultMax = 100

// BoundsOf reads the bounds of a ScaledObject. They hold every count KEDA 2.21.2 writes for its
// configuration (pkg/scaling/executor/scale_scaledobjects.go and, for a pause,
// controllers/keda/scaledobject_controller.go) and every count of the HPA it derives
// (minReplicaCount, or 1 when it is 0, to maxReplicaCount):
//   - the paused count, while PausedReplicasAnnotation is set: the controller deletes the HPA
//     and writes that count itself;
//   - minReplicaCount when the workload falls below it, and idleReplicaCount, below it, when
//     the triggers are inactive;
//   - minReplicaCount, or 1 when it is 0, when the triggers activate a workload at zero or
//     activation is forced (KEDA refuses a maxReplicaCount below 1 when minReplicaCount is 0);
//   - fallback.replicas when a scaler fails, if it is set and not 0. The 2.21.2 executor does
//     not write it: the HPA reaches it through the fallback metric, within its own bounds, so
//     this bound is wider than what KEDA writes, never narrower.
//
// A ScaledObject being deleted bounds nothing (ok is false): KEDA's finalizer may restore the
// count the workload had before KEDA scaled it (restoreToOriginalReplicaCount). A field it
// cannot read is an error.
//
// One HPA write can fall outside the bounds: KEDA sets Paused=True and stops its scale loop
// before it deletes the HPA, and a write the HPA makes in that window is refused. The
// controller's write of the paused count still lands, so the pause completes.
func BoundsOf(so *unstructured.Unstructured) (b Bounds, ok bool, err error) {
	if so.GetDeletionTimestamp() != nil {
		return Bounds{}, false, nil
	}
	paused, isPaused, err := pausedCount(so)
	if err != nil {
		return Bounds{}, false, err
	}
	if isPaused {
		return Bounds{Min: paused, Max: paused, Paused: true}, true, nil
	}
	count := func(fields ...string) (int32, bool, error) {
		v, found, err := unstructured.NestedFieldNoCopy(so.Object, append([]string{"spec"}, fields...)...)
		if err != nil || !found || v == nil {
			return 0, false, err
		}
		n, isInt := v.(int64)
		if !isInt || n < 0 || n > 1<<31-1 {
			return 0, false, fmt.Errorf("ScaledObject %s/%s: spec.%s is %v, not a replica count",
				so.GetNamespace(), so.GetName(), strings.Join(fields, "."), v)
		}
		return int32(n), true, nil
	}
	minimum, _, err := count("minReplicaCount")
	if err != nil {
		return Bounds{}, false, err
	}
	maximum, found, err := count("maxReplicaCount")
	if err != nil {
		return Bounds{}, false, err
	}
	if !found {
		maximum = kedaDefaultMax
	}
	b = Bounds{Min: minimum, Max: maximum}
	if idle, found, err := count("idleReplicaCount"); err != nil {
		return Bounds{}, false, err
	} else if found && idle < b.Min {
		b.Min = idle
	}
	if fallback, found, err := count("fallback", "replicas"); err != nil {
		return Bounds{}, false, err
	} else if found && fallback != 0 {
		b.Min, b.Max = min(b.Min, fallback), max(b.Max, fallback)
	}
	return b, true, nil
}

// ScaledObjectOf reads the canonical ScaledObject of the workload named target, or nil when
// there is none. Absence is only concluded from a listing that succeeded and came back empty:
// a 404, which is also the answer of a version the API no longer serves, says nothing.
func ScaledObjectOf(ctx context.Context, reader client.Reader, namespace, target string) (*unstructured.Unstructured, error) {
	name := ScaledObjectName(target)
	// An empty namespace would list every namespace.
	if namespace == "" {
		return nil, fmt.Errorf("list ScaledObject %s: no namespace", name)
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(ScaledObjectGVK.GroupVersion().WithKind(ScaledObjectGVK.Kind + "List"))
	err := reader.List(ctx, list, client.InNamespace(namespace),
		client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("metadata.name", name)})
	if err != nil {
		return nil, fmt.Errorf("list ScaledObject %s/%s: %w", namespace, name, err)
	}
	switch len(list.Items) {
	case 0:
		return nil, nil
	case 1:
		if list.Items[0].GetName() != name {
			return nil, fmt.Errorf("the listing of ScaledObject %s/%s by name returned %s", namespace, name, list.Items[0].GetName())
		}
		return &list.Items[0], nil
	default:
		return nil, fmt.Errorf("the listing of ScaledObject %s/%s by name returned %d objects", namespace, name, len(list.Items))
	}
}

// pausedCount reads PausedReplicasAnnotation of a ScaledObject.
func pausedCount(so *unstructured.Unstructured) (int32, bool, error) {
	value, found := so.GetAnnotations()[PausedReplicasAnnotation]
	// A ScaledObject being deleted ends its pause: the garbage collector may wait on the
	// deletion of the Deployment it owns.
	if !found || so.GetDeletionTimestamp() != nil {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(value, 10, 32)
	if err != nil || n < 0 {
		return 0, false, fmt.Errorf("ScaledObject %s/%s: annotation %s is %q, not a replica count",
			so.GetNamespace(), so.GetName(), PausedReplicasAnnotation, value)
	}
	return int32(n), true, nil
}

// replicas reads spec.replicas of a Deployment or of its Scale. Validating admission runs
// after defaulting, so a Deployment without it is malformed; a Scale omits it at zero.
func replicas(raw []byte) (int32, error) {
	var obj struct {
		Kind string `json:"kind"`
		Spec struct {
			Replicas *int32 `json:"replicas"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return 0, err
	}
	if obj.Spec.Replicas == nil {
		if obj.Kind == "Scale" {
			return 0, nil
		}
		return 0, errors.New("spec.replicas is not set")
	}
	return *obj.Spec.Replicas, nil
}

// objectName reads metadata.name of an object.
func objectName(raw []byte) string {
	var obj struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.Metadata.Name
}

// completesDeletion reports whether req is an update of a Deployment being deleted that
// removes its last finalizer, which the API server stores as the deletion.
func completesDeletion(req *admissionv1.AdmissionRequest) bool {
	if req.Operation != admissionv1.Update || req.SubResource != "" {
		return false
	}
	var old, obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if json.Unmarshal(req.OldObject.Raw, &old) != nil || json.Unmarshal(req.Object.Raw, &obj) != nil {
		// Unreadable: treated as a deletion, which the guard refuses during a pause.
		return true
	}
	return old.Metadata.DeletionTimestamp != nil && len(obj.Metadata.Finalizers) == 0
}
