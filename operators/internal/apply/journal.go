// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// OpKind is the kind of effect an operation has.
type OpKind string

const (
	OpCreate OpKind = "create"
	OpApply  OpKind = "apply"
	OpDelete OpKind = "delete"
)

// Operation is one effect on the API server, recorded before it starts.
type Operation struct {
	// ID is also the Audit-ID of the request, so the audit log can name its outcome.
	ID       string    `json:"id"`
	Kind     OpKind    `json:"kind"`
	Ref      ObjectRef `json:"ref"`
	Revision int64     `json:"revision"`
	// Started is when the operation was recorded, before its request could be sent.
	Started time.Time `json:"started"`
}

// Journal records operations durably. Begin returns only after the record is persisted.
type Journal interface {
	Begin(ctx context.Context, op Operation) error
	Complete(ctx context.Context, id string) error
	Pending(ctx context.Context) ([]Operation, error)
	// Created returns every CREATE this journal ever recorded, operation ID to the object it
	// created (ObjectRef.String), so an object that lost its labels is still recognised by
	// its operation annotation, and a copy of that annotation on another object is not.
	Created(ctx context.Context) (map[string]string, error)
}

// ConfigMapJournal keeps the journal in one ConfigMap, written with optimistic concurrency.
// The cell operator moves it to the EnvironmentRelease status in phase 4; the protocol is the
// same.
type ConfigMapJournal struct {
	Client    client.Client
	Reader    client.Reader
	Namespace string
	Name      string
}

const (
	journalPendingPrefix = "pending."
	journalCreatedPrefix = "created."
)

// Begin persists op.
func (j *ConfigMapJournal) Begin(ctx context.Context, op Operation) error {
	raw, err := json.Marshal(op)
	if err != nil {
		return fmt.Errorf("journal: encode %s: %w", op.ID, err)
	}
	return j.mutate(ctx, func(data map[string]string) {
		data[journalPendingPrefix+op.ID] = string(raw)
		if op.Kind == OpCreate {
			data[journalCreatedPrefix+op.ID] = op.Ref.String()
		}
	})
}

// Complete removes the pending record of id.
func (j *ConfigMapJournal) Complete(ctx context.Context, id string) error {
	return j.mutate(ctx, func(data map[string]string) {
		delete(data, journalPendingPrefix+id)
	})
}

// Pending returns the operations not completed, in a stable order.
func (j *ConfigMapJournal) Pending(ctx context.Context) ([]Operation, error) {
	cm, err := j.read(ctx)
	if err != nil || cm == nil {
		return nil, err
	}
	var out []Operation
	for k, v := range cm.Data {
		if len(k) <= len(journalPendingPrefix) || k[:len(journalPendingPrefix)] != journalPendingPrefix {
			continue
		}
		var op Operation
		if err := json.Unmarshal([]byte(v), &op); err != nil {
			return nil, fmt.Errorf("journal: decode %s: %w", k, err)
		}
		out = append(out, op)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

// Created returns every recorded CREATE, operation ID to object.
func (j *ConfigMapJournal) Created(ctx context.Context) (map[string]string, error) {
	cm, err := j.read(ctx)
	if err != nil || cm == nil {
		return map[string]string{}, err
	}
	out := map[string]string{}
	for k, v := range cm.Data {
		if len(k) > len(journalCreatedPrefix) && k[:len(journalCreatedPrefix)] == journalCreatedPrefix {
			out[k[len(journalCreatedPrefix):]] = v
		}
	}
	return out, nil
}

func (j *ConfigMapJournal) read(ctx context.Context) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	err := j.Reader.Get(ctx, client.ObjectKey{Namespace: j.Namespace, Name: j.Name}, cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("journal: read: %w", err)
	}
	return cm, nil
}

// mutate reads, changes and writes the ConfigMap. A conflict means another writer changed it
// between the read and the write; the change is applied again on the new content.
func (j *ConfigMapJournal) mutate(ctx context.Context, change func(map[string]string)) error {
	for attempt := 0; attempt < 5; attempt++ {
		cm, err := j.read(ctx)
		if err != nil {
			return err
		}
		if cm == nil {
			cm = &corev1.ConfigMap{}
			cm.Namespace = j.Namespace
			cm.Name = j.Name
			cm.Data = map[string]string{}
			change(cm.Data)
			err = j.Client.Create(ctx, cm, client.FieldOwner(ManagerDeclarative))
		} else {
			if cm.Data == nil {
				cm.Data = map[string]string{}
			}
			change(cm.Data)
			err = j.Client.Update(ctx, cm, client.FieldOwner(ManagerDeclarative))
		}
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("journal: write: %w", err)
		}
		return nil
	}
	return fmt.Errorf("journal: %s/%s kept changing under five writes in a row", j.Namespace, j.Name)
}

// Resolve closes every pending operation that has evidence of its end in the API server and
// returns the ones that do not.
//   - CREATE ended when the object carries its operation annotation (it reached storage), or
//     when the audit log shows the request finished with a refusal.
//   - APPLY ended when the object holds the operation's revision or a newer one, or when the
//     audit log shows the request finished.
//   - DELETE ended when the object is gone, has another UID or is being deleted, or when the
//     audit log shows the request finished.
//   - Any operation ended without effect when the audit log holds no record of it and it is
//     older than NotReceivedAfter: no request of it can still reach the API server.
//
// A request the API server answered with a timeout (504) stays open: its write may still land.
func (a *Applier) Resolve(ctx context.Context) ([]Operation, error) {
	pending, err := a.Journal.Pending(ctx)
	if err != nil {
		return nil, err
	}
	var open []Operation
	for _, op := range pending {
		done, err := a.ended(ctx, op)
		if err != nil {
			return nil, err
		}
		if !done {
			open = append(open, op)
			continue
		}
		if err := a.Journal.Complete(ctx, op.ID); err != nil {
			return nil, err
		}
	}
	return open, nil
}

func (a *Applier) ended(ctx context.Context, op Operation) (bool, error) {
	live, err := a.get(ctx, op.Ref)
	if err != nil {
		return false, err
	}
	switch op.Kind {
	case OpCreate:
		if live != nil && live.GetAnnotations()[AnnotationOperation] == op.ID {
			return true, nil
		}
		return a.auditEnded(ctx, op, func(code int) bool { return code >= 400 && code != 504 })
	case OpApply:
		if live != nil && revisionOf(live) >= op.Revision {
			return true, nil
		}
		return a.auditEnded(ctx, op, func(code int) bool { return code != 504 })
	case OpDelete:
		if live == nil || live.GetUID() != op.Ref.UID || live.GetDeletionTimestamp() != nil {
			return true, nil
		}
		return a.auditEnded(ctx, op, func(code int) bool { return code != 504 })
	}
	return false, fmt.Errorf("journal: unknown operation kind %q", op.Kind)
}

// auditEnded reads the audit log. A logged end counts when ended accepts its code; no record
// at all counts once the operation is older than NotReceivedAfter.
func (a *Applier) auditEnded(ctx context.Context, op Operation, ended func(code int) bool) (bool, error) {
	if a.Audit == nil {
		return false, nil
	}
	code, found, err := a.Audit.Outcome(ctx, op.ID)
	if err != nil {
		return false, fmt.Errorf("audit outcome of %s: %w", op.ID, err)
	}
	if found {
		return ended(code), nil
	}
	return a.NotReceivedAfter > 0 && !op.Started.IsZero() && time.Since(op.Started) > a.NotReceivedAfter, nil
}

func revisionOf(u *unstructured.Unstructured) int64 {
	rev, err := strconv.ParseInt(u.GetLabels()[LabelRevision], 10, 64)
	if err != nil {
		return -1
	}
	return rev
}
