// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	webhookutil "k8s.io/apiserver/pkg/util/webhook"
)

// webhookCallFailure is the answer the API server's validating dispatcher returns when it
// cannot call a webhook whose failure policy is Fail (k8s.io/apiserver
// pkg/admission/plugin/webhook/validating/dispatcher.go): built with its own types, so the
// shape is the API server's, not a copy of it.
func webhookCallFailure(webhook string) error {
	return apierrors.NewInternalError(&webhookutil.ErrCallingWebhook{
		WebhookName: webhook,
		Reason:      fmt.Errorf("failed to call webhook: %w", context.DeadlineExceeded),
		Status:      apierrors.NewInternalError(context.DeadlineExceeded),
	})
}

// The admission chain refused the request before storage: a later webhook timed out
// (#1246), or the barrier's own answer never reached the API server.
func TestAnAdmissionRefusalIsAnAnswer(t *testing.T) {
	for _, webhook := range []string{"policy.sigstore.dev", "barrier.runtime.getloopscale.com"} {
		ev, ok := FromAnswer("a1", webhookCallFailure(webhook))
		if !ok {
			t.Fatalf("%s: the admission chain's refusal is not evidence", webhook)
		}
		a := Attempt{ID: "a1", Verb: VerbCreate, UID: "u1"}
		if err := ev.about(a); err != nil {
			t.Errorf("%s: the evidence does not end the attempt: %v", webhook, err)
		}
	}
}

// A 5xx that does not come from the admission chain may still be stored, or was stored: the
// handler still runs behind a 504, and etcd may apply a write it timed out on. Neither its
// code nor a message that reads like the dispatcher's makes it an answer.
func TestNoOther5xxIsAnAnswer(t *testing.T) {
	withCauses := func(code int32, reason metav1.StatusReason, causes ...string) error {
		// The message is the one NewInternalError builds from the first cause, so that each
		// case differs from the dispatcher's answer in what its name says only.
		s := metav1.Status{Status: metav1.StatusFailure, Code: code, Reason: reason, Message: "Internal error occurred: " + causes[0],
			Details: &metav1.StatusDetails{}}
		for _, c := range causes {
			s.Details.Causes = append(s.Details.Causes, metav1.StatusCause{Message: c})
		}
		return &apierrors.StatusError{ErrStatus: s}
	}
	call := `failed calling webhook "policy.sigstore.dev": failed to call webhook: context deadline exceeded`
	for name, err := range map[string]error{
		"etcd timed out":                    apierrors.NewInternalError(errors.New("etcdserver: request timed out")),
		"504 while the handler runs":        apierrors.NewTimeoutError("request did not complete within requested timeout", 0),
		"503":                               apierrors.NewServiceUnavailable("error validating webhook response"),
		"the dispatcher's text, no cause":   &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonInternalError, Message: "Internal error occurred: " + call}},
		"two causes":                        withCauses(500, metav1.StatusReasonInternalError, call, "and another"),
		"another reason":                    withCauses(500, metav1.StatusReasonServerTimeout, call),
		"another code":                      withCauses(503, metav1.StatusReasonInternalError, call),
		"a 504 with the dispatcher's cause": withCauses(http.StatusGatewayTimeout, metav1.StatusReasonTimeout, call),
		// client-go's status for a 500 whose body is no Status: a proxy in front of the API
		// server that answers the dispatcher's text.
		"a proxy's text body": apierrors.NewGenericServerResponse(http.StatusInternalServerError, "create",
			schema.GroupResource{Resource: "configmaps"}, "cm", call, 0, true),
		"a typed cause": func() error {
			err := withCauses(500, metav1.StatusReasonInternalError, call).(*apierrors.StatusError)
			err.ErrStatus.Details.Causes[0].Type = metav1.CauseTypeUnexpectedServerResponse
			return err
		}(),
		"another message": func() error {
			err := withCauses(500, metav1.StatusReasonInternalError, call).(*apierrors.StatusError)
			err.ErrStatus.Message = "an error on the way"
			return err
		}(),
	} {
		if ev, ok := FromAnswer("a1", err); ok {
			t.Errorf("%s: taken as evidence (%s)", name, ev)
		}
	}
}

// The audit log's end of the request carries the same answer: it ends the operator's
// attempt, and a controller's that the barrier admitted, where an audit log exists.
func TestAnAdmissionRefusalInTheAuditLogEndsTheAttempt(t *testing.T) {
	a := Attempt{ID: "a1", Writer: "operator", Verb: VerbCreate, Version: "v1", Resource: "configmaps", Namespace: "env", Name: "cm", UID: "u1"}
	end := auditOf(a, StageResponseComplete, 500, false)
	end.Reason = metav1.StatusReasonInternalError
	call := `failed calling webhook "policy.sigstore.dev": failed to call webhook: context deadline exceeded`
	end.Message, end.Causes = "Internal error occurred: "+call, []metav1.StatusCause{{Message: call}}
	ev, ok, err := FromAudit(a, []AuditEvent{auditOf(a, StageRequestReceived, 0, false), end})
	if err != nil || !ok {
		t.Fatalf("the audit log's admission refusal ends nothing: ok %v, %v", ok, err)
	}
	if err := ev.about(a); err != nil {
		t.Fatal(err)
	}
	storage := end
	storage.Message, storage.Causes = "Internal error occurred: etcdserver: request timed out", []metav1.StatusCause{{Message: "etcdserver: request timed out"}}
	if _, ok, err := FromAudit(a, []AuditEvent{storage}); ok || err != nil {
		t.Errorf("a storage 500 in the audit log ended the attempt: ok %v, %v", ok, err)
	}
}

// The audit event of an admission refusal keeps the reason and the causes of its status.
func TestAuditEventKeepsTheReasonAndTheCausesOfItsStatus(t *testing.T) {
	ev, err := DecodeAuditEvent([]byte(`{"auditID":"a1","stage":"ResponseComplete","verb":"create",
		"responseStatus":{"code":500,"reason":"InternalError","message":"Internal error occurred: failed calling webhook \"w\": x",
		"details":{"causes":[{"message":"failed calling webhook \"w\": x"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Reason != metav1.StatusReasonInternalError || ev.Message != `Internal error occurred: failed calling webhook "w": x` ||
		len(ev.Causes) != 1 || ev.Causes[0].Message != `failed calling webhook "w": x` || ev.Causes[0].Type != "" {
		t.Fatalf("decoded %+v", ev)
	}
}
