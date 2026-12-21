// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package createuid is a validating admission webhook that never refuses anything. On every
// CREATE it is sent, it answers with an audit annotation holding the UID the API server gave
// the new object. The API server assigns system fields (the UID among them) before it runs
// validating admission, and writes a webhook's audit annotations into the request's audit
// event at every level, Metadata included. So the audit event of a CREATE names the UID it
// stored even where the audit policy does not log response bodies, as EKS's does not for
// ConfigMaps, Secrets and custom resources.
//
// Admission alone never proves the object was stored: the request can still fail after it.
// The operator binds a CREATE to a UID only from the request's ResponseComplete event with a
// 2xx code, which carries this annotation.
package createuid

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WebhookName is the name of the webhook in its ValidatingWebhookConfiguration. The API
// server prefixes the webhook's audit annotation keys with it.
const WebhookName = "create-uid.runtime.getloopscale.com"

// annotationKey is the key the webhook answers with.
const annotationKey = "object-uid"

// AuditAnnotation is the key of the annotation in the audit event.
const AuditAnnotation = WebhookName + "/" + annotationKey

// maxReview bounds the AdmissionReview body read: the API server sends at most 3 MiB objects
// (etcd's request limit), plus the review around it.
const maxReview = 4 << 20

// Handler answers AdmissionReview v1 requests.
func Handler() http.Handler {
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
		out := &admissionv1.AdmissionReview{TypeMeta: review.TypeMeta, Response: answer(review.Request)}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(out); err != nil {
			http.Error(w, fmt.Sprintf("encode the answer: %v", err), http.StatusInternalServerError)
		}
	})
}

// answer allows the request, and for a CREATE names the UID of the object in it. The UID of
// the review (req.UID) identifies the admission call, not the object, and is never used.
func answer(req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	resp := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	if req.Operation != admissionv1.Create {
		return resp
	}
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(req.Object.Raw, &obj); err != nil || obj.Metadata.UID == "" {
		// Nothing to name: the audit event then carries no UID, and the operator keeps the
		// CREATE open with that diagnosis. The request itself is never refused.
		return resp
	}
	resp.AuditAnnotations = map[string]string{annotationKey: string(obj.Metadata.UID)}
	return resp
}
