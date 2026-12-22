// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package createuid is the validating admission webhook every CREATE of the operator goes
// through. It does two things.
//
// It fences the CREATE on the operator's journal. The operator records the CREATE (open)
// before it sends it, and the object carries the operation's ID in an annotation. Before the
// webhook lets a CREATE of the operator through, it moves that operation from open to
// admitted by one conditional update of the journal. A recovery that finds no proof of a
// CREATE closes it by the conditional update from open to aborted. The two updates race on
// the journal's resourceVersion, so exactly one wins: an aborted CREATE is refused here when
// its request arrives late, and an admitted one stays open until its terminal evidence. A
// CREATE of the operator without an operation, and one whose operation is not open, are
// refused. Requests of other users are not fenced: a restore, or anyone copying the
// annotation, is told apart by the user of its audit events.
//
// It names the UID of what a CREATE stores. The API server assigns system fields (the UID
// among them) before it runs validating admission, and writes a webhook's audit annotations
// into the request's audit event at every level, Metadata included. So the audit event of a
// CREATE names the UID it stored even where the audit policy does not log response bodies,
// as EKS's does not for ConfigMaps, Secrets and custom resources.
//
// Admission alone never proves the object was stored: another admission step or storage can
// still refuse it. The operator binds a CREATE to a UID only from the request's
// ResponseComplete event with a 2xx code, which carries the annotation.
//
// The webhook configuration must use failurePolicy Fail, sideEffects NoneOnDryRun, and match
// every kind the operator creates: a CREATE the webhook did not see is not fenced.
package createuid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// WebhookName is the name of the webhook in its ValidatingWebhookConfiguration. The API
// server prefixes the webhook's audit annotation keys with it.
const WebhookName = "create-uid.runtime.getloopscale.com"

// annotationKey is the key the webhook answers with.
const annotationKey = "object-uid"

// AuditAnnotation is the key of the annotation in the audit event.
const AuditAnnotation = WebhookName + "/" + annotationKey

// OperationAnnotation holds, on an object the operator creates, the journal operation of the
// CREATE.
const OperationAnnotation = "runtime.getloopscale.com/operation"

// Request is a CREATE of the operator as the webhook sees it: the operation its object names,
// the object it would store, and the UID the API server gave that object.
type Request struct {
	Operation string
	Group     string
	Resource  string
	Namespace string
	Name      string
	UID       types.UID
}

// Fence admits a CREATE on the operator's journal: the conditional update from open to
// admitted. Any error refuses the request.
type Fence interface {
	Admit(ctx context.Context, req Request) error
}

// Config is who the webhook fences, and on what.
type Config struct {
	// Operator is the username the operator's requests are authenticated as.
	Operator string
	Fence    Fence
}

// maxReview bounds the AdmissionReview body read: the API server sends at most 3 MiB objects
// (etcd's request limit), plus the review around it.
const maxReview = 4 << 20

// Handler answers AdmissionReview v1 requests.
func Handler(cfg Config) (http.Handler, error) {
	if cfg.Operator == "" || cfg.Fence == nil {
		return nil, errors.New("create-uid: the webhook needs the operator's username and a fence")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxReview+1))
		if err != nil {
			http.Error(w, fmt.Sprintf("read the review: %v", err), http.StatusBadRequest)
			return
		}
		if len(body) > maxReview {
			http.Error(w, "the review is larger than 4 MiB", http.StatusRequestEntityTooLarge)
			return
		}
		review := &admissionv1.AdmissionReview{}
		if err := json.Unmarshal(body, review); err != nil {
			http.Error(w, fmt.Sprintf("decode the review: %v", err), http.StatusBadRequest)
			return
		}
		if review.Request == nil {
			http.Error(w, "the review has no request", http.StatusBadRequest)
			return
		}
		out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: cfg.answer(r.Context(), review.Request)}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(out); err != nil {
			http.Error(w, fmt.Sprintf("encode the answer: %v", err), http.StatusInternalServerError)
		}
	}), nil
}

// answer fences a CREATE of the operator and, for every CREATE it allows, names the UID of
// the object in it. The UID of the review (req.UID) identifies the admission call, not the
// object, and is never used.
func (cfg Config) answer(ctx context.Context, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	resp := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	if req.Operation != admissionv1.Create {
		return resp
	}
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	decodeErr := json.Unmarshal(req.Object.Raw, &obj)
	// A dry run stores nothing, and the fence is a side effect: the webhook is registered with
	// sideEffects NoneOnDryRun and leaves the journal alone.
	dryRun := req.DryRun != nil && *req.DryRun
	if req.UserInfo.Username == cfg.Operator && !dryRun {
		if decodeErr != nil {
			return deny(req, fmt.Sprintf("the operator's CREATE carries no readable object: %v", decodeErr))
		}
		id := obj.Metadata.Annotations[OperationAnnotation]
		if id == "" {
			return deny(req, fmt.Sprintf("a CREATE by the operator must name its journal operation in the %s annotation", OperationAnnotation))
		}
		fenced := Request{
			Operation: id, Group: req.Resource.Group, Resource: req.Resource.Resource,
			Namespace: req.Namespace, Name: obj.Metadata.Name, UID: obj.Metadata.UID,
		}
		if err := cfg.Fence.Admit(ctx, fenced); err != nil {
			return deny(req, fmt.Sprintf("operation %s is not admitted: %v", id, err))
		}
	}
	if decodeErr != nil || obj.Metadata.UID == "" {
		// Nothing to name: the audit event then carries no UID, and the operator keeps the
		// CREATE open with that diagnosis.
		return resp
	}
	resp.AuditAnnotations = map[string]string{annotationKey: string(obj.Metadata.UID)}
	return resp
}

func deny(req *admissionv1.AdmissionRequest, message string) *admissionv1.AdmissionResponse {
	return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: false, Result: &metav1.Status{
		Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: message,
	}}
}
