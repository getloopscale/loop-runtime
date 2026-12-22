// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getloopscale/loop-runtime/operators/internal/createuid"
)

// ErrContradictoryEvidence: the audit log holds an event for an operation's Audit-ID that
// does not match the operation (another verb, resource or object), or more than one end for
// a request sent once. Nothing is concluded from it.
var ErrContradictoryEvidence = errors.New("audit evidence contradicts the operation")

// OpenOperation is an operation without evidence of its end, and what is missing.
type OpenOperation struct {
	Operation
	Missing string
}

func (o OpenOperation) String() string {
	return fmt.Sprintf("%s %s %s (started %s): %s", o.Kind, o.Ref, o.ID, o.Started.UTC().Format("15:04:05.000"), o.Missing)
}

// judgement is what the evidence says about one operation.
type judgement struct {
	ended bool
	// stored: a CREATE reached storage (the object carried its annotation, or the audit log
	// shows a 2xx).
	stored bool
	// bound is the UID the audit log shows the CREATE stored. Only this binds an object to the
	// operation: its annotation and labels can be copied onto another object.
	bound   types.UID
	reason  string
	missing string
	// diagnose: what is missing will not arrive by waiting (the CREATE was stored and no
	// event will ever name its UID); it is kept in the journal for whoever decides.
	diagnose bool
}

// judge decides from positive evidence only whether an operation can still change anything.
//
//   - A conditional write (APPLY, PATCH, DELETE) names the UID and resourceVersion it read,
//     and the API server refuses it once the object is past that version or gone (an apply
//     sent without the UID would create the object again). It has ended when the
//     object is gone, has another UID, or has another resourceVersion; or when the audit log
//     shows its request ended with a definite answer.
//   - A CREATE is unconditional: an admitted request may reach storage at any later moment,
//     even after the name was freed. It has ended only when the object carries its operation
//     annotation, or when the audit log shows its request ended with a definite answer (2xx
//     stored it; 4xx refused it).
//
// A timeout (504), any other 5xx and a panic are not definite: the write may have been
// stored, or may still be. No evidence keeps the operation open, however old it is.
func judge(op Operation, live *unstructured.Unstructured, events []AuditEvent, identity string) (judgement, error) {
	end, err := terminalEvent(op, events, identity)
	if err != nil {
		return judgement{}, err
	}
	switch op.Kind {
	case OpCreate:
		if end != nil && end.Stage == StageResponseComplete && end.Code >= 200 && end.Code < 300 {
			uid, err := storedUID(*end)
			if err != nil {
				return judgement{}, err
			}
			switch {
			case uid != "" && identity != "":
				return judgement{ended: true, stored: true, bound: uid, reason: fmt.Sprintf("the audit log shows HTTP %d storing UID %s", end.Code, uid)}, nil
			case live == nil:
				// Whatever it stored is gone: nothing of it is left to clean up.
				return judgement{ended: true, stored: true, reason: fmt.Sprintf("the audit log shows HTTP %d and the name is free", end.Code)}, nil
			case uid != "":
				return judgement{missing: "no operator identity is configured, so the audit event cannot be tied to the operator's request"}, nil
			default:
				return judgement{diagnose: true, missing: fmt.Sprintf("the audit log shows HTTP %d but names no UID (no %s annotation, no response body): the identity of what it stored is indeterminate", end.Code, createuid.AuditAnnotation)}, nil
			}
		}
		if live != nil && live.GetAnnotations()[AnnotationOperation] == op.ID && end == nil {
			// The annotation proves the CREATE was stored (whoever copied it read the stored
			// object), but not which UID it stored: the object may be a clone.
			return judgement{missing: "the object carries the operation annotation, but no audit event binds its UID to the CREATE (the annotation can be copied)"}, nil
		}
	case OpApply, OpPatch, OpDelete:
		if op.Ref.UID == "" || op.Ref.ResourceVersion == "" {
			// Without both preconditions the object's state proves nothing: an apply
			// without a UID may still create the object again.
			break
		}
		switch {
		case live == nil:
			return judgement{ended: true, reason: "the object is gone, so the precondition can no longer hold"}, nil
		case op.Ref.UID != "" && live.GetUID() != op.Ref.UID:
			return judgement{ended: true, reason: "another object holds the name, so the UID precondition can no longer hold"}, nil
		case live.GetResourceVersion() != op.Ref.ResourceVersion:
			return judgement{ended: true, reason: fmt.Sprintf("the object moved from resourceVersion %s to %s", op.Ref.ResourceVersion, live.GetResourceVersion())}, nil
		}
	default:
		return judgement{}, fmt.Errorf("journal: unknown operation kind %q", op.Kind)
	}
	if end == nil {
		return judgement{missing: "no object evidence and no terminal audit event"}, nil
	}
	if end.Stage == StagePanic {
		return judgement{missing: "the request panicked in the API server; its write may have been stored"}, nil
	}
	switch {
	case end.Code >= 200 && end.Code < 300:
		return judgement{ended: true, reason: fmt.Sprintf("the audit log shows HTTP %d", end.Code)}, nil
	case end.Code >= 400 && end.Code < 500:
		return judgement{ended: true, reason: fmt.Sprintf("the audit log shows HTTP %d", end.Code)}, nil
	default:
		return judgement{missing: fmt.Sprintf("the audit log shows HTTP %d, which does not say whether the write was stored", end.Code)}, nil
	}
}

// storedUID is the UID an audit event of a CREATE names: the webhook's annotation, or the
// response body where the policy logs it. Two different ones contradict each other.
func storedUID(ev AuditEvent) (types.UID, error) {
	annotated := types.UID(ev.Annotations[createuid.AuditAnnotation])
	switch {
	case annotated != "" && ev.ObjectUID != "" && annotated != ev.ObjectUID:
		return "", fmt.Errorf("%w: %s names UID %s in its annotation and %s in its response", ErrContradictoryEvidence, ev.AuditID, annotated, ev.ObjectUID)
	case annotated != "":
		return annotated, nil
	default:
		return ev.ObjectUID, nil
	}
}

// terminalEvent checks every event of the operation's Audit-ID against the operation (its
// verb, REST path and object, and the operator's identity when one is configured) and returns
// its end, if logged.
func terminalEvent(op Operation, events []AuditEvent, identity string) (*AuditEvent, error) {
	verb := map[OpKind]string{OpCreate: "create", OpApply: "patch", OpPatch: "patch", OpDelete: "delete"}[op.Kind]
	var end *AuditEvent
	for i := range events {
		ev := events[i]
		if ev.AuditID != op.ID {
			return nil, fmt.Errorf("%w: event of %s returned for %s", ErrContradictoryEvidence, ev.AuditID, op.ID)
		}
		if ev.Verb != verb || ev.APIGroup != op.Ref.GVK.Group || ev.Resource != op.Resource ||
			ev.Subresource != op.Subresource || ev.Namespace != op.Ref.Namespace || ev.Name != op.Ref.Name {
			return nil, fmt.Errorf("%w: %s is a %s of %s/%s/%s %s/%s, the operation is a %s of %s",
				ErrContradictoryEvidence, op.ID, ev.Verb, ev.APIGroup, ev.Resource, ev.Subresource, ev.Namespace, ev.Name, op.Kind, op.Ref)
		}
		if identity != "" && ev.User != identity {
			return nil, fmt.Errorf("%w: %s was sent by %q, the operator is %q", ErrContradictoryEvidence, op.ID, ev.User, identity)
		}
		if ev.Stage != StageResponseComplete && ev.Stage != StagePanic {
			continue
		}
		if end != nil {
			return nil, fmt.Errorf("%w: %s ended twice (%s %d, %s %d), but the transport sends one request per operation",
				ErrContradictoryEvidence, op.ID, end.Stage, end.Code, ev.Stage, ev.Code)
		}
		end = &ev
	}
	return end, nil
}

// Resolve closes every pending operation that has evidence of its end, records the identity
// of every object a CREATE is proven to have stored and still exists, and returns the
// operations that stay open with what each one lacks. An audit source that cannot answer
// fails the call: nothing is concluded without it.
func (a *Applier) Resolve(ctx context.Context) ([]OpenOperation, error) {
	pending, err := a.Journal.Pending(ctx)
	if err != nil {
		return nil, err
	}
	var open []OpenOperation
	for _, op := range pending {
		live, err := a.get(ctx, op.Ref)
		if err != nil {
			return nil, err
		}
		j, err := judge(op, live, nil, a.Identity)
		if err != nil {
			return nil, err
		}
		if !j.ended && a.Audit != nil {
			events, err := a.Audit.Events(ctx, op.ID)
			if err != nil {
				return nil, fmt.Errorf("audit events of %s: %w", op.ID, err)
			}
			if j, err = judge(op, live, events, a.Identity); err != nil {
				return nil, err
			}
		}
		if !j.ended && op.Kind == OpCreate {
			closed, missing, err := a.abortUnproven(ctx, op, live)
			if err != nil {
				return nil, err
			}
			if closed {
				continue
			}
			j.missing += missing
		}
		if !j.ended {
			if a.Audit == nil {
				j.missing += "; no audit source is configured"
			}
			if j.diagnose {
				if err := a.Journal.SetDiagnosis(ctx, op.ID, j.missing); err != nil {
					return nil, err
				}
			}
			open = append(open, OpenOperation{Operation: op, Missing: j.missing})
			continue
		}
		var rec *Record
		if op.Kind == OpCreate && live != nil && j.bound != "" && live.GetUID() == j.bound {
			r := a.record(live, op.ID)
			rec = &r
		}
		if err := a.Journal.Complete(ctx, op.ID, rec); err != nil {
			return nil, err
		}
	}
	return open, nil
}

// indeterminate builds the error of a decision that waits on open operations.
func indeterminate(open []OpenOperation) error {
	lines := make([]string, 0, len(open))
	for _, o := range open {
		lines = append(lines, o.String())
	}
	return fmt.Errorf("%w: %d open: %s", ErrIndeterminate, len(open), strings.Join(lines, "; "))
}

// abortUnproven closes a CREATE that has no proof of its end by the conditional update from
// open to aborted (ConfigMapJournal.Abort). It wins only while the create-uid webhook has not
// admitted the request; from then on no request of the operation passes admission, so
// nothing it would store can appear, and the CREATE ends as never applied. When the webhook
// admitted it first, the CREATE stays open until its terminal evidence.
//
// An object that carries the operation's annotation is never aborted under: it was stored by
// a request the fence did not see (a webhook configuration that misses the kind), and its
// identity is still to be proven.
func (a *Applier) abortUnproven(ctx context.Context, op Operation, live *unstructured.Unstructured) (bool, string, error) {
	if live != nil && live.GetAnnotations()[AnnotationOperation] == op.ID {
		return false, "; an object carrying the operation exists, its identity is still to be proven", nil
	}
	err := a.Journal.Abort(ctx, op.ID)
	if errors.Is(err, ErrAdmitted) {
		return false, "; the create-uid webhook admitted the request, its terminal evidence decides", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("abort the CREATE of operation %s: %w", op.ID, err)
	}
	return true, "", nil
}
