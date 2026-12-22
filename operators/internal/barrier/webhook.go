// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AttemptAnnotation names, on an object the operator writes, the attempt that writes it.
const AttemptAnnotation = "runtime.getloopscale.com/attempt"

// GenerationAnnotation names, on an object the operator writes, the operator generation that
// sent the attempt.
const GenerationAnnotation = "runtime.getloopscale.com/generation"

// Admitter puts an attempt on the record of its environment, or refuses it.
type Admitter interface {
	Admit(ctx context.Context, environment string, a Attempt) error
}

// WebhookConfig is who the webhook fences, and where.
type WebhookConfig struct {
	// Writer is the username the operator's requests are authenticated as. Requests of other
	// users pass untouched.
	Writer string
	Record Admitter
	// Environment maps the namespace of an object to its environment; false refuses the
	// write.
	Environment func(namespace string) (string, bool)
}

// maxReview bounds the AdmissionReview body read: objects are at most 3 MiB (etcd's request
// limit), and the review carries the old object too on an update.
const maxReview = 8 << 20

// Handler answers AdmissionReview v1 requests. It must be registered with failurePolicy
// Fail, sideEffects NoneOnDryRun, for CREATE and UPDATE of every kind the operator writes: a
// write the webhook did not see is not on record.
func Handler(cfg WebhookConfig) (http.Handler, error) {
	if cfg.Writer == "" || cfg.Record == nil || cfg.Environment == nil {
		return nil, errors.New("barrier: the webhook needs the writer's username, a record and an environment mapping")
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

// AttemptOf builds the attempt an admission request of the operator carries.
func AttemptOf(req *admissionv1.AdmissionRequest) (Attempt, error) {
	var obj, old struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if err := json.Unmarshal(req.Object.Raw, &obj); err != nil {
		return Attempt{}, fmt.Errorf("the request carries no readable object: %w", err)
	}
	a := Attempt{
		ID: obj.Metadata.Annotations[AttemptAnnotation], Writer: req.UserInfo.Username,
		Group: req.Resource.Group, Resource: req.Resource.Resource, Namespace: req.Namespace, Name: obj.Metadata.Name,
	}
	if a.ID == "" {
		return Attempt{}, fmt.Errorf("a write of the operator must name its attempt in the %s annotation", AttemptAnnotation)
	}
	gen, err := strconv.ParseInt(obj.Metadata.Annotations[GenerationAnnotation], 10, 64)
	if err != nil {
		return Attempt{}, fmt.Errorf("a write of the operator must name its generation in the %s annotation: %w", GenerationAnnotation, err)
	}
	a.Generation = gen
	switch req.Operation {
	case admissionv1.Create:
		a.Verb, a.UID = VerbCreate, obj.Metadata.UID
		if a.UID == "" {
			return Attempt{}, errors.New("the API server gave the object no UID before admission")
		}
	case admissionv1.Update:
		if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
			return Attempt{}, fmt.Errorf("the update carries no readable old object: %w", err)
		}
		// The API server checks the update's resourceVersion against the stored object before
		// admission, so the old object's version is the one the write is conditional on.
		a.Verb, a.UID, a.ResourceVersion = VerbUpdate, old.Metadata.UID, old.Metadata.ResourceVersion
	default:
		return Attempt{}, fmt.Errorf("the barrier admits CREATE and UPDATE, not %s", req.Operation)
	}
	return a, nil
}

func (cfg WebhookConfig) answer(ctx context.Context, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	resp := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: true}
	if req.UserInfo.Username != cfg.Writer {
		return resp
	}
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return resp
	}
	// A dry run stores nothing, and the record is a side effect: the webhook is registered
	// with sideEffects NoneOnDryRun and leaves the record alone.
	if req.DryRun != nil && *req.DryRun {
		return resp
	}
	a, err := AttemptOf(req)
	if err != nil {
		return deny(req, err.Error())
	}
	env, ok := cfg.Environment(req.Namespace)
	if !ok {
		return deny(req, fmt.Sprintf("namespace %q belongs to no environment", req.Namespace))
	}
	if err := cfg.Record.Admit(ctx, env, a); err != nil {
		return deny(req, fmt.Sprintf("attempt %s is not admitted: %v", a.ID, err))
	}
	return resp
}

func deny(req *admissionv1.AdmissionRequest, message string) *admissionv1.AdmissionResponse {
	return &admissionv1.AdmissionResponse{UID: req.UID, Allowed: false, Result: &metav1.Status{
		Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: message,
	}}
}
