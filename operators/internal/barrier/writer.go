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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Writer sends the operator's writes of one environment through the barrier and resolves
// them. Client must be built from a rest.Config passed through SendAuditIDs, so each request
// carries its attempt as its Audit-ID and is sent once.
type Writer struct {
	Client client.Client
	// Reader reads objects from the API server, never from a cache.
	Reader      client.Reader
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

func (w *Writer) stamp(obj client.Object) (string, error) {
	id, err := NewAttemptID()
	if err != nil {
		return "", err
	}
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[AttemptAnnotation] = id
	ann[GenerationAnnotation] = strconv.FormatInt(w.Generation, 10)
	obj.SetAnnotations(ann)
	return id, nil
}

// settle resolves the attempt on its own answer when the answer is definite. It returns the
// write's error, joined with the record's when the resolution failed.
func (w *Writer) settle(ctx context.Context, id string, err error) (string, error) {
	if ev, ok := FromAnswer(id, err); ok {
		if rerr := w.Record.Resolve(ctx, w.Environment, ev); rerr != nil {
			return id, errors.Join(err, fmt.Errorf("resolve attempt %s on its answer: %w", id, rerr))
		}
	}
	return id, err
}

// Create sends obj as a new attempt and returns the attempt's ID with the API server's answer.
func (w *Writer) Create(ctx context.Context, obj client.Object) (string, error) {
	id, err := w.stamp(obj)
	if err != nil {
		return "", err
	}
	return w.settle(ctx, id, w.Client.Create(WithAuditID(ctx, id), obj))
}

// Update sends obj as a new attempt, conditional on the resourceVersion obj carries: an
// update without one could be stored after the object moved, and no read would ever end it.
func (w *Writer) Update(ctx context.Context, obj client.Object) (string, error) {
	if obj.GetResourceVersion() == "" || obj.GetUID() == "" {
		return "", errors.New("barrier: an update must carry the UID and resourceVersion it is conditional on")
	}
	id, err := w.stamp(obj)
	if err != nil {
		return "", err
	}
	return w.settle(ctx, id, w.Client.Update(WithAuditID(ctx, id), obj))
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
		live, err := w.read(ctx, a)
		if err != nil {
			return nil, err
		}
		ev, ok := FromRead(a, live)
		missing := "the read of the object does not end it"
		if !ok && w.Audit != nil {
			events, err := w.Audit.Events(ctx, a.ID)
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

// read gets the attempt's object from the API server; nil when there is none.
func (w *Writer) read(ctx context.Context, a Attempt) (client.Object, error) {
	gvk, err := w.Client.RESTMapper().KindFor(schema.GroupVersionResource{Group: a.Group, Resource: a.Resource})
	if err != nil {
		return nil, fmt.Errorf("kind of %s.%s: %w", a.Resource, a.Group, err)
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	err = w.Reader.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: a.Name}, u)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s %s/%s: %w", gvk.Kind, a.Namespace, a.Name, err)
	}
	return u, nil
}
