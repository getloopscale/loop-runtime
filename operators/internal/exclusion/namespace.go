// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package exclusion keeps an environment's namespaces to what the operator created in them.
//
// An environment's namespaces carry ExclusiveLabel from their creation. The admission webhook
// refuses every CREATE in them by anyone but the operator, the controllers the barrier fences
// and the control-plane users that populate every namespace, every update by anyone else that makes an object name an owner it
// did not name, and any change of the label by anyone, the operator included, through the
// namespace or its subresources. So the deletion of the namespaces removes nothing that belongs to someone
// else, and no one the barrier does not fence can hang a dependent from a root. The proof that they are empty, which ends the environment, is
// barrier.Verifier's.
package exclusion

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

const (
	// ExclusiveLabel marks a namespace of an environment; its value is the environment.
	ExclusiveLabel = barrier.EnvironmentLabel
	// WebhookName is the name the admission webhook is registered under.
	WebhookName = "exclusive.runtime.getloopscale.com"

	maxReview = 8 << 20
)

// Admission decides who writes in the namespaces of an environment.
type Admission struct {
	// Operator is the username of the operator.
	Operator string
	// System are the usernames of the control plane that create objects in every namespace
	// (the publisher of kube-root-ca.crt, the service account controller).
	System []string
	// Controllers are the controllers the barrier fences in the environments
	// (barrier.WebhookConfig.Controllers, cert-manager in a cell): the barrier puts their
	// writes that add a dependent on record and refuses those that name a root no longer
	// live, so here they write like the operator. A cell gives both webhooks the same list.
	Controllers []string
}

// Handler answers AdmissionReview v1 requests. It must be registered as Webhooks describes.
func (a Admission) Handler() (http.Handler, error) {
	if a.Operator == "" {
		return nil, errors.New("exclusion: the webhook needs the operator's username")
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
		out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: a.Decide(review.Request)}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(out); err != nil {
			http.Error(w, fmt.Sprintf("encode the answer: %v", err), http.StatusInternalServerError)
		}
	}), nil
}

// Webhooks are the registrations of the handler at client: CREATE of every namespaced
// resource in the namespaces that carry ExclusiveLabel, and every UPDATE there that adds an
// owner, and UPDATE of those namespaces and of their status and finalize subresources. Both
// fail closed. The barrier fences the writes of the operator and of the controllers only: an
// update that added an owner by anyone else would reach no barrier, and could be stored after
// that owner, a root, was retired. So a control plane controller not in System cannot adopt
// an orphan in an environment either; the operator deletes with foreground propagation and
// leaves no orphan there to adopt.
func Webhooks(client admissionregistrationv1.WebhookClientConfig) []admissionregistrationv1.ValidatingWebhook {
	labeled := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: ExclusiveLabel, Operator: metav1.LabelSelectorOpExists}}}
	hook := func(name string, rule admissionregistrationv1.RuleWithOperations) admissionregistrationv1.ValidatingWebhook {
		fail, none, timeout := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone, int32(10)
		return admissionregistrationv1.ValidatingWebhook{
			Name: name, ClientConfig: client, Rules: []admissionregistrationv1.RuleWithOperations{rule},
			FailurePolicy: &fail, SideEffects: &none, TimeoutSeconds: &timeout, AdmissionReviewVersions: []string{"v1"},
		}
	}
	namespaced, cluster := admissionregistrationv1.NamespacedScope, admissionregistrationv1.ClusterScope
	objects := hook("objects."+WebhookName, admissionregistrationv1.RuleWithOperations{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
		Rule:       admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}, Scope: &namespaced}})
	objects.NamespaceSelector = labeled
	// Every CREATE, and only the updates that add an owner: the others pass without a call.
	objects.MatchConditions = []admissionregistrationv1.MatchCondition{{
		Name: "creates-or-adds-an-owner", Expression: "request.operation == 'CREATE' || (" + barrier.AddsDependentCEL + ")",
	}}
	namespaces := hook("namespaces."+WebhookName, admissionregistrationv1.RuleWithOperations{
		Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
		Rule: admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"},
			Resources: []string{"namespaces", "namespaces/status", "namespaces/finalize"}, Scope: &cluster}})
	namespaces.ObjectSelector = labeled
	return []admissionregistrationv1.ValidatingWebhook{objects, namespaces}
}

// Decide answers one admission request.
func (a Admission) Decide(req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	allow := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	deny := func(format string, args ...any) *admissionv1.AdmissionResponse {
		msg := WebhookName + ": " + fmt.Sprintf(format, args...)
		return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: false,
			Result: &metav1.Status{Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: msg}}
	}
	// A namespace's labels can change through the namespace and through its status and
	// finalize subresources: every UPDATE of it is checked. The label is set when the
	// namespace is created and changes for no one, the operator included: a namespace that
	// became an environment later could hold what the guards of an environment refuse at
	// admission, created before they applied.
	if req.Resource.Group == "" && req.Resource.Resource == "namespaces" {
		if req.Operation != admissionv1.Update {
			return allow
		}
		before, had, err := label(req.OldObject.Raw)
		if err != nil {
			return deny("the old namespace is unreadable: %v", err)
		}
		after, has, err := label(req.Object.Raw)
		if err != nil {
			return deny("the namespace is unreadable: %v", err)
		}
		// An empty value is a label too: the webhooks select the environments by the key.
		if before != after || had != has {
			return deny("the label %s of namespace %s is set when the namespace is created and does not change", ExclusiveLabel, req.Name)
		}
		return allow
	}
	user := req.UserInfo.Username
	if user == a.Operator || slices.Contains(a.System, user) || slices.Contains(a.Controllers, user) {
		return allow
	}
	switch req.Operation {
	case admissionv1.Create:
		return deny("namespace %s belongs to an environment; only the operator creates in it", req.Namespace)
	case admissionv1.Update:
		before, err := owners(req.OldObject.Raw)
		if err != nil {
			return deny("the old object is unreadable: %v", err)
		}
		after, err := owners(req.Object.Raw)
		if err != nil {
			return deny("the object is unreadable: %v", err)
		}
		if barrier.AddsOwner(before, after) {
			return deny("namespace %s belongs to an environment; only the operator adds an owner to an object in it", req.Namespace)
		}
	}
	return allow
}

// owners returns the owner references of an object.
func owners(raw []byte) ([]metav1.OwnerReference, error) {
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	return obj.Metadata.OwnerReferences, nil
}

// label returns the value of ExclusiveLabel on a namespace and whether the namespace has it.
func label(raw []byte) (string, bool, error) {
	var ns struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &ns); err != nil {
		return "", false, err
	}
	value, ok := ns.Metadata.Labels[ExclusiveLabel]
	return value, ok, nil
}
