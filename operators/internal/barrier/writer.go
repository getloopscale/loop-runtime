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
	"k8s.io/apimachinery/pkg/api/meta"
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

// observation is what a read of an attempt's object found: the object, or nil when a
// successful listing proved there is none; unknown says why neither could be established.
type observation struct {
	live    client.Object
	unknown string
}

// observe reads the attempt's object at the exact group, version and resource the attempt
// was sent to, by a consistent listing of its namespace filtered on its name. Absence is only
// concluded from a listing that succeeded and came back empty. A 404, or a version the API no
// longer serves, says nothing: the attempt may still be stored through the version it used.
func (w *Writer) observe(ctx context.Context, a Attempt) (observation, error) {
	gvr := schema.GroupVersionResource{Group: a.Group, Version: a.Version, Resource: a.Resource}
	gvk, err := w.Client.RESTMapper().KindFor(gvr)
	if meta.IsNoMatchError(err) {
		return observation{unknown: fmt.Sprintf("the API does not serve %s now, so its object cannot be read", gvr)}, nil
	}
	if err != nil {
		return observation{}, fmt.Errorf("kind of %s: %w", gvr, err)
	}
	if gvk.Group != a.Group || gvk.Version != a.Version {
		return observation{unknown: fmt.Sprintf("%s maps to %s, not to the version the attempt used", gvr, gvk)}, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	err = w.Reader.List(ctx, list, client.InNamespace(a.Namespace), client.MatchingFields{"metadata.name": a.Name})
	if apierrors.IsNotFound(err) {
		return observation{unknown: fmt.Sprintf("the listing of %s answered 404", gvr)}, nil
	}
	if err != nil {
		return observation{}, fmt.Errorf("list %s %s/%s: %w", gvk.Kind, a.Namespace, a.Name, err)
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
