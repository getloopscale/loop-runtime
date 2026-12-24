// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Writer sends the operator's writes of one environment through the barrier and resolves
// them. Client must be built from a rest.Config passed through SendAuditIDs, so each request
// carries its attempt as its Audit-ID and is sent once.
type Writer struct {
	Client client.Client
	// Dynamic lists objects at the exact resource an attempt was sent to, from the API
	// server, never from a cache.
	Dynamic     dynamic.Interface
	Record      *Store
	Environment string
	Generation  int64
	// Audit is the audit log, when the cluster has one the operator can read.
	Audit AuditLog
}

// NewAttemptID returns a fresh attempt ID.
func NewAttemptID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("attempt ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// settle resolves the attempt on its own answer when the answer is definite. It returns the
// write's error, joined with the record's when the resolution failed.
func (w *Writer) settle(ctx context.Context, id string, err error) (string, error) {
	if ev, ok := FromAnswer(id, err); ok {
		if rerr := w.Record.Resolve(ctx, w.Environment, ev); rerr != nil {
			return id, errors.Join(err, &resolveError{attempt: id, err: rerr, evidence: ev})
		}
	}
	return id, err
}

// resolveError is a resolution of an attempt on its definite answer that did not reach the
// record: the attempt stays open, and only that answer, or a read that ends it, closes it.
type resolveError struct {
	attempt string
	err     error
	// evidence is the answer that ends the attempt.
	evidence Evidence
}

// Unresolved returns the evidence of every definite answer err carries whose resolution did
// not reach the record: the answer of the write that returned err, and of the writes it made
// before returning (a hand back). Only an answer the write itself received is returned, never
// the status of another request err also carries, so resolving each is safe. A caller that
// resolves them ends attempts no read could end: a CREATE refused because another object holds
// its name.
func Unresolved(err error) []Evidence {
	var out []Evidence
	var walk func(error)
	walk = func(err error) {
		if err == nil {
			return
		}
		if r, ok := err.(*resolveError); ok {
			out = append(out, r.evidence)
			return
		}
		switch u := err.(type) {
		case interface{ Unwrap() []error }:
			for _, e := range u.Unwrap() {
				walk(e)
			}
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		}
	}
	walk(err)
	return out
}

func (e *resolveError) Error() string {
	return fmt.Sprintf("resolve attempt %s on its answer: %v", e.attempt, e.err)
}

func (e *resolveError) Unwrap() error { return e.err }

// Create sends obj as a new attempt and returns the attempt's ID with the API server's answer.
func (w *Writer) Create(ctx context.Context, obj client.Object) (string, error) {
	id, err := NewAttemptID()
	if err != nil {
		return "", err
	}
	err = w.Client.Create(WithAuditID(ctx, id), obj, client.FieldOwner(FieldManager(w.Generation, id)))
	return w.settle(ctx, id, err)
}

// Update sends obj as a new attempt, conditional on the UID and resourceVersion obj carries.
// An update without a resourceVersion, or with zero (which the API server reads as none), is
// unconditional: it could be stored after the object moved, and no read would ever end it.
func (w *Writer) Update(ctx context.Context, obj client.Object) (string, error) {
	rv, err := strconv.ParseUint(obj.GetResourceVersion(), 10, 64)
	if err != nil || rv == 0 || obj.GetUID() == "" {
		return "", fmt.Errorf("barrier: an update must carry the UID and a nonzero resourceVersion it is conditional on, got UID %q and resourceVersion %q",
			obj.GetUID(), obj.GetResourceVersion())
	}
	id, err := NewAttemptID()
	if err != nil {
		return "", err
	}
	err = w.Client.Update(WithAuditID(ctx, id), obj, client.FieldOwner(FieldManager(w.Generation, id)))
	return w.settle(ctx, id, err)
}

// OpenAttempt is a pending attempt the evidence available does not end.
type OpenAttempt struct {
	Attempt
	Missing string
}

// ResolvePending looks for evidence of every pending attempt of the environment (a read of
// its object, then the audit log) and resolves those it finds. It returns the attempts that
// stay pending.
func (w *Writer) ResolvePending(ctx context.Context) ([]OpenAttempt, error) {
	r, err := w.Record.Get(ctx, w.Environment)
	if err != nil {
		return nil, err
	}
	var open []OpenAttempt
	for _, id := range r.PendingIDs() {
		a := r.Pending[id]
		obs, err := w.observe(ctx, a)
		if err != nil {
			return nil, err
		}
		var ev Evidence
		ok := false
		missing := obs.unknown
		if missing == "" {
			if ev, ok = FromRead(a, obs.live); !ok {
				missing = "the read of the object does not end it"
			}
		}
		if !ok && w.Audit != nil {
			var events []AuditEvent
			if a.Controller {
				events, err = w.Audit.Annotated(ctx, a.auditAnnotation())
			} else {
				events, err = w.Audit.Events(ctx, a.ID)
			}
			if err != nil {
				return nil, fmt.Errorf("audit events of %s: %w", a.ID, err)
			}
			if ev, ok, err = FromAudit(a, events); err != nil {
				return nil, err
			}
			missing += ", and the audit log holds no definite end"
		}
		if !ok {
			if w.Audit == nil {
				missing += ", and no audit log is configured"
			}
			open = append(open, OpenAttempt{Attempt: a, Missing: missing})
			continue
		}
		if err := w.Record.Resolve(ctx, w.Environment, ev); err != nil {
			return nil, err
		}
	}
	return open, nil
}

// observation is what a read of an attempt's object found: the object, or nil when a
// successful listing proved there is none; unknown says why neither could be established.
type observation struct {
	live    client.Object
	unknown string
}

// observe reads the attempt's object at the exact group, version and resource the attempt
// was sent to, by a consistent listing of its namespace filtered on its name. The listing goes
// to that resource directly: no kind is derived from it, so no mapping can send it to another
// collection. Absence is only concluded from a listing that succeeded and came back empty. A
// 404, or a version the API no longer serves, says nothing: the attempt may still be stored
// through the version it used.
func (w *Writer) observe(ctx context.Context, a Attempt) (observation, error) {
	gvr := schema.GroupVersionResource{Group: a.Group, Version: a.Version, Resource: a.Resource}
	list, err := w.Dynamic.Resource(gvr).Namespace(a.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", a.Name).String(),
	})
	if apierrors.IsNotFound(err) {
		return observation{unknown: fmt.Sprintf("the listing of %s answered 404", gvr)}, nil
	}
	if err != nil {
		return observation{}, fmt.Errorf("list %s %s/%s: %w", gvr, a.Namespace, a.Name, err)
	}
	switch len(list.Items) {
	case 0:
		return observation{}, nil
	case 1:
		if list.Items[0].GetName() != a.Name {
			return observation{}, fmt.Errorf("the listing of %s/%s by name returned %s", a.Namespace, a.Name, list.Items[0].GetName())
		}
		return observation{live: &list.Items[0]}, nil
	default:
		return observation{}, fmt.Errorf("the listing of %s/%s by name returned %d objects", a.Namespace, a.Name, len(list.Items))
	}
}
