// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// EvidenceKind is how the operator learned that an attempt can no longer change anything.
type EvidenceKind string

const (
	// EvidenceAnswer: the operator received the attempt's own answer, and the answer is
	// definite (2xx stored it, a 4xx other than 408 refused it, or the admission chain
	// refused it before storage: admissionRefusal).
	EvidenceAnswer EvidenceKind = "answer"
	// EvidenceStoredUID: a read from the API server found the object with the UID the webhook
	// recorded for this CREATE. Only the object this attempt stored carries that UID.
	EvidenceStoredUID EvidenceKind = "stored-uid"
	// EvidencePrecondition: the object an update is conditional on is gone, or holds another
	// UID or resourceVersion, so the update can no longer be stored.
	EvidencePrecondition EvidenceKind = "precondition"
	// EvidenceAudit: the audit log holds the definite end of the attempt's request.
	EvidenceAudit EvidenceKind = "audit"
)

// Evidence is what ends one pending attempt. It is built only from what the operator observed:
// never from what the API server did internally and never answered.
type Evidence struct {
	Attempt string
	Kind    EvidenceKind
	// Code is the HTTP status of an answer or of an audit event.
	Code int
	// Admission is set when that answer is the admission chain's refusal (admissionRefusal):
	// a 500 that is definite, unlike any other.
	Admission bool
	// UID and ResourceVersion are what a read found; Gone is set when it found no object.
	UID             types.UID
	ResourceVersion string
	Gone            bool
}

func (e Evidence) String() string {
	switch e.Kind {
	case EvidenceAnswer, EvidenceAudit:
		if e.Admission {
			return fmt.Sprintf("%s of %s: HTTP %d, refused by the admission chain", e.Kind, e.Attempt, e.Code)
		}
		return fmt.Sprintf("%s of %s: HTTP %d", e.Kind, e.Attempt, e.Code)
	case EvidenceStoredUID:
		return fmt.Sprintf("%s of %s: UID %s", e.Kind, e.Attempt, e.UID)
	default:
		if e.Gone {
			return fmt.Sprintf("%s of %s: the object is gone", e.Kind, e.Attempt)
		}
		return fmt.Sprintf("%s of %s: UID %s at resourceVersion %s", e.Kind, e.Attempt, e.UID, e.ResourceVersion)
	}
}

// definite reports whether an HTTP status says the request will never be stored later: 2xx
// stored it, a 4xx other than 408 refused it. A 408, a 5xx (504 among them, which the API
// server returns while the handler may still run) and no answer at all say nothing, except
// the one 500 admissionRefusal recognizes.
func definite(code int) bool {
	return (code >= 200 && code < 300) || (code >= 400 && code < 500 && code != 408)
}

// webhookCallFailed starts the one cause of the status the API server answers when its
// admission chain cannot call a webhook whose failure policy is Fail: the dispatcher returns
// apierrors.NewInternalError of a webhookutil.ErrCallingWebhook, whose message this is
// (k8s.io/apiserver pkg/admission/plugin/webhook/validating/dispatcher.go and mutating's).
const webhookCallFailed = `failed calling webhook "`

// internalErrorPrefix starts the message of apierrors.NewInternalError, before its cause.
const internalErrorPrefix = "Internal error occurred: "

// admissionRefusal reports whether a status is that answer. The admission chain runs before
// storage, in the handler that answers: mutating webhooks before the object reaches the
// registry, validating ones in the registry's create and update validation, before the write
// to etcd. A request whose chain failed is never stored, so the answer is definite (#1246).
// Every other 5xx says nothing: a 504 comes while the handler may still run, and a 500 from
// storage may follow a write etcd still applies. Only the exact shape NewInternalError gives
// counts, never the code alone or a message: the code, the reason, one cause with no type
// that is the dispatcher's, and the message built from it. client-go turns a 500 whose body is
// not a Status into one with a typed cause (UnexpectedServerResponse) and another message, so
// a proxy's text that reads like the dispatcher's is no such answer. This holds for the
// resources kube-apiserver serves itself, built-in and custom ones, the only ones the barrier
// fences: an aggregated API server answers on its own.
func admissionRefusal(code int, reason metav1.StatusReason, message string, causes []metav1.StatusCause) bool {
	return code == http.StatusInternalServerError && reason == metav1.StatusReasonInternalError &&
		len(causes) == 1 && causes[0].Type == "" && strings.HasPrefix(causes[0].Message, webhookCallFailed) &&
		message == internalErrorPrefix+causes[0].Message
}

// causesOf returns the causes of a status.
func causesOf(s metav1.Status) []metav1.StatusCause {
	if s.Details == nil {
		return nil
	}
	return s.Details.Causes
}

// about checks that e is evidence of the end of a.
func (e Evidence) about(a Attempt) error {
	if e.Attempt != a.ID {
		return fmt.Errorf("%w: evidence of %s for attempt %s", ErrEvidenceMismatch, e.Attempt, a.ID)
	}
	switch e.Kind {
	case EvidenceAnswer, EvidenceAudit:
		if !definite(e.Code) && !(e.Admission && e.Code == http.StatusInternalServerError) {
			return fmt.Errorf("%w: HTTP %d is not a definite answer", ErrEvidenceMismatch, e.Code)
		}
	case EvidenceStoredUID:
		if a.Verb != VerbCreate || a.UID == "" || e.UID != a.UID {
			return fmt.Errorf("%w: %s %s recorded UID %q, the read found %q", ErrEvidenceMismatch, a.Verb, a.ID, a.UID, e.UID)
		}
	case EvidencePrecondition:
		if a.Verb != VerbUpdate || a.ResourceVersion == "" {
			return fmt.Errorf("%w: %s %s has no precondition", ErrEvidenceMismatch, a.Verb, a.ID)
		}
		if !e.Gone && e.UID == a.UID && e.ResourceVersion == a.ResourceVersion {
			return fmt.Errorf("%w: the object still holds UID %s at resourceVersion %s", ErrEvidenceMismatch, a.UID, a.ResourceVersion)
		}
	default:
		return fmt.Errorf("%w: unknown evidence %q", ErrEvidenceMismatch, e.Kind)
	}
	return nil
}

// FromAnswer is the evidence the answer to an attempt's own request gives, if any. A nil
// error is a 2xx. An error that is not an API status (the client gave up, the connection
// broke) carries no answer.
func FromAnswer(attempt string, err error) (Evidence, bool) {
	code := 200
	admission := false
	if err != nil {
		var status apierrors.APIStatus
		if !errors.As(err, &status) {
			return Evidence{}, false
		}
		s := status.Status()
		code = int(s.Code)
		admission = admissionRefusal(code, s.Reason, s.Message, causesOf(s))
	}
	if !definite(code) && !admission {
		return Evidence{}, false
	}
	return Evidence{Attempt: attempt, Kind: EvidenceAnswer, Code: code, Admission: admission}, true
}

// FromRead is the evidence a read of the attempt's object gives, if any; live is nil when the
// read found no object. For a CREATE, only the object with the UID recorded at admission ends
// it: finding no object proves nothing, since the CREATE may still be stored. For an update,
// the object gone or moved past the version the update is conditional on ends it; the object
// still at that version proves nothing.
func FromRead(a Attempt, live client.Object) (Evidence, bool) {
	ev := Evidence{Attempt: a.ID}
	switch a.Verb {
	case VerbCreate:
		if live == nil || a.UID == "" || live.GetUID() != a.UID {
			return Evidence{}, false
		}
		ev.Kind, ev.UID = EvidenceStoredUID, live.GetUID()
	case VerbUpdate:
		ev.Kind = EvidencePrecondition
		if live == nil {
			ev.Gone = true
		} else {
			ev.UID, ev.ResourceVersion = live.GetUID(), live.GetResourceVersion()
		}
	default:
		return Evidence{}, false
	}
	if ev.about(a) != nil {
		return Evidence{}, false
	}
	return ev, true
}

// FromAudit is the evidence the audit log gives about an attempt, if any: for the operator's
// attempt, the events of its Audit-ID (AuditLog.Events); for a controller's, the events of
// the one request annotated with it (AuditLog.Annotated with ControllerAuditAnnotation). Every
// event must be of that one request and match the attempt in what its stage carries (verb,
// resource, namespace and writer always; the name once the request is decoded, which a
// CREATE's RequestReceived event is not, nor any event of a controller's CREATE by generated
// name); one that does not, or two ends of a request sent once, are contradictory and conclude
// nothing. The end counts only when it names, in the barrier's audit annotation, the attempt
// the barrier put on record for this request.
func FromAudit(a Attempt, events []AuditEvent) (Evidence, bool, error) {
	verbs := map[Verb][]string{VerbCreate: {"create"}, VerbUpdate: {"update", "patch"}}[a.Verb]
	auditID, annotation := a.ID, AuditAnnotation
	if a.cleanup() {
		annotation = CleanupAuditAnnotation
	}
	if a.Controller {
		// A controller sends its writes as it likes: an apply that creates is a patch, and an
		// update may create where the resource allows it.
		verbs = map[Verb][]string{VerbCreate: {"create", "patch", "update"}, VerbUpdate: {"update", "patch"}}[a.Verb]
		annotation = a.auditAnnotation()
		if len(events) > 0 {
			auditID = events[0].AuditID
		}
	}
	var end *AuditEvent
	for i := range events {
		ev := events[i]
		if ev.AuditID != auditID {
			return Evidence{}, false, fmt.Errorf("%w: event of %s returned for %s", ErrContradictoryEvidence, ev.AuditID, a.ID)
		}
		verbOK := false
		for _, v := range verbs {
			verbOK = verbOK || ev.Verb == v
		}
		unnamed := ev.Name == "" && a.Verb == VerbCreate && (ev.Stage == StageRequestReceived || a.Controller)
		named := ev.Name == a.Name || unnamed
		if !verbOK || ev.APIGroup != a.Group || ev.Resource != a.Resource || ev.Subresource != a.Subresource ||
			ev.Namespace != a.Namespace || !named || ev.User != a.Writer {
			return Evidence{}, false, fmt.Errorf("%w: %s is a %s of %s/%s %s/%s by %s at %s, the attempt is a %s of %s/%s %s/%s by %s",
				ErrContradictoryEvidence, a.ID, ev.Verb, ev.APIGroup, ev.Resource, ev.Namespace, ev.Name, ev.User, ev.Stage,
				a.Verb, a.Group, a.Resource, a.Namespace, a.Name, a.Writer)
		}
		if ev.Stage != StageResponseComplete && ev.Stage != StagePanic {
			continue
		}
		if end != nil {
			return Evidence{}, false, fmt.Errorf("%w: %s ended twice", ErrContradictoryEvidence, a.ID)
		}
		end = &ev
	}
	admission := end != nil && admissionRefusal(end.Code, end.Reason, end.Message, end.Causes)
	if end == nil || end.Stage == StagePanic || (!definite(end.Code) && !admission) {
		return Evidence{}, false, nil
	}
	if (end.Code < 300 || a.Controller) && end.Annotations[annotation] != a.ID {
		// A request the barrier did not admit as this attempt says nothing about it.
		return Evidence{}, false, nil
	}
	return Evidence{Attempt: a.ID, Kind: EvidenceAudit, Code: end.Code, Admission: admission}, true, nil
}

// ErrContradictoryEvidence is returned when the audit log holds an event for an attempt's
// Audit-ID that does not match the attempt. Nothing is concluded from it.
var ErrContradictoryEvidence = errors.New("audit evidence contradicts the attempt")
