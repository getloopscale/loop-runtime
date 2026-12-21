// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// OpKind is the kind of effect an operation has.
type OpKind string

const (
	// OpCreate is a CREATE. It is the only unconditional write: nothing in storage stops it
	// once the API server admitted it.
	OpCreate OpKind = "create"
	// OpApply is a server side apply conditional on the resourceVersion that was read.
	OpApply OpKind = "apply"
	// OpPatch is a merge patch conditional on the resourceVersion that was read.
	OpPatch OpKind = "patch"
	// OpDelete is a DELETE conditional on the UID and resourceVersion that were read.
	OpDelete OpKind = "delete"
)

// Operation is one effect on the API server, recorded before its request is built.
type Operation struct {
	// ID is also the Audit-ID of the request, so the audit log can name its outcome. The
	// transport sends at most one request per ID (SendAuditIDs).
	ID   string    `json:"id"`
	Kind OpKind    `json:"kind"`
	Ref  ObjectRef `json:"ref"`
	// Resource and Subresource are the REST path the request goes to, for matching audit
	// events.
	Resource    string `json:"resource"`
	Subresource string `json:"subresource,omitempty"`
	Revision    int64  `json:"revision"`
	Generation  int64  `json:"generation"`
	// Started is when the operation was recorded. It is shown in diagnostics and is never
	// evidence: a request can reach the API server at any time after it.
	Started time.Time `json:"started"`
}

// Record is the confirmed identity of an object this owner created: its REST identity and the
// UID the API server gave it. Prune deletes nothing without one.
type Record struct {
	Group     string    `json:"group"`
	Version   string    `json:"version"`
	Kind      string    `json:"kind"`
	Resource  string    `json:"resource"`
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid"`
	OwnerUID  string    `json:"ownerUID"`
	// Revision is the newest revision of the owner confirmed to have written the object.
	Revision int64 `json:"revision"`
	// Operation is the CREATE that made it.
	Operation string `json:"operation"`
}

// Phase is the state of the journal's generation.
type Phase string

const (
	// PhaseOpen admits every operation of the current generation.
	PhaseOpen Phase = "Open"
	// PhaseClosing admits only DELETEs: the generation is ending, and nothing it starts from
	// now on can create or change an object.
	PhaseClosing Phase = "Closing"
)

// State is the generation the journal admits operations for, and its phase.
type State struct {
	Generation int64
	Phase      Phase
}

var (
	// ErrJournalMissing: the journal record does not exist. It is never read as an empty
	// journal, because losing it would otherwise erase every operation in flight.
	ErrJournalMissing = errors.New("operation journal does not exist")
	// ErrGenerationClosed: the generation is closing and refuses the operation.
	ErrGenerationClosed = errors.New("the generation is closing")
	// ErrStaleGeneration: the operation belongs to a generation the journal no longer admits.
	ErrStaleGeneration = errors.New("the operation's generation is not the journal's")
)

// ConfigMapJournal keeps the journal of one environment in one ConfigMap of a platform
// namespace, outside every namespace the environment's deletion removes. Every change is an
// update conditional on the resourceVersion read, so closing a generation and recording an
// operation are serialized on the same record: whichever lands second sees the first.
type ConfigMapJournal struct {
	Client    client.Client
	Reader    client.Reader
	Namespace string
	Name      string
}

const (
	keyGeneration    = "generation"
	keyPhase         = "phase"
	prefixPending    = "pending."
	prefixCreate     = "create."
	prefixObject     = "object."
	prefixState      = "state."
	journalConflicts = 10
)

// Open creates the journal for generation, open. A journal that already exists is accepted
// only when it is that generation and open.
func (j *ConfigMapJournal) Open(ctx context.Context, generation int64) error {
	cm := &corev1.ConfigMap{}
	cm.Namespace = j.Namespace
	cm.Name = j.Name
	cm.Data = map[string]string{keyGeneration: strconv.FormatInt(generation, 10), keyPhase: string(PhaseOpen)}
	err := j.Client.Create(ctx, cm, client.FieldOwner(ManagerDeclarative))
	if apierrors.IsAlreadyExists(err) {
		st, err := j.State(ctx)
		if err != nil {
			return err
		}
		if st.Generation != generation || st.Phase != PhaseOpen {
			return fmt.Errorf("journal %s/%s holds generation %d %s, not %d Open", j.Namespace, j.Name, st.Generation, st.Phase, generation)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("journal: create %s/%s: %w", j.Namespace, j.Name, err)
	}
	return nil
}

// State returns the generation and phase.
func (j *ConfigMapJournal) State(ctx context.Context) (State, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return State{}, err
	}
	return stateOf(cm.Data)
}

func stateOf(data map[string]string) (State, error) {
	gen, err := strconv.ParseInt(data[keyGeneration], 10, 64)
	if err != nil {
		return State{}, fmt.Errorf("journal: generation %q: %w", data[keyGeneration], err)
	}
	phase := Phase(data[keyPhase])
	if phase != PhaseOpen && phase != PhaseClosing {
		return State{}, fmt.Errorf("journal: unknown phase %q", phase)
	}
	return State{Generation: gen, Phase: phase}, nil
}

// Close moves generation to Closing. From the moment the update lands, Begin refuses every
// operation of the generation but DELETE.
func (j *ConfigMapJournal) Close(ctx context.Context, generation int64) error {
	return j.mutate(ctx, func(data map[string]string) error {
		st, err := stateOf(data)
		if err != nil {
			return err
		}
		if st.Generation != generation {
			return fmt.Errorf("%w: close %d, journal holds %d", ErrStaleGeneration, generation, st.Generation)
		}
		data[keyPhase] = string(PhaseClosing)
		return nil
	})
}

// Begin persists op, on condition that the journal admits it: its generation is the current
// one, and the generation is open, or closing and op is a DELETE.
func (j *ConfigMapJournal) Begin(ctx context.Context, op Operation) error {
	raw, err := json.Marshal(op)
	if err != nil {
		return fmt.Errorf("journal: encode %s: %w", op.ID, err)
	}
	return j.mutate(ctx, func(data map[string]string) error {
		st, err := stateOf(data)
		if err != nil {
			return err
		}
		if st.Generation != op.Generation {
			return fmt.Errorf("%w: operation of %d, journal holds %d", ErrStaleGeneration, op.Generation, st.Generation)
		}
		if st.Phase != PhaseOpen && op.Kind != OpDelete {
			return fmt.Errorf("%w: generation %d refuses a %s of %s", ErrGenerationClosed, st.Generation, op.Kind, op.Ref)
		}
		data[prefixPending+op.ID] = string(raw)
		if op.Kind == OpCreate {
			data[prefixCreate+op.ID] = string(raw)
		}
		return nil
	})
}

// Complete removes the pending record of id and, when rec is set, records the confirmed
// identity of the object the operation wrote.
func (j *ConfigMapJournal) Complete(ctx context.Context, id string, rec *Record) error {
	var raw []byte
	if rec != nil {
		var err error
		if raw, err = json.Marshal(rec); err != nil {
			return fmt.Errorf("journal: encode record of %s: %w", rec.UID, err)
		}
	}
	return j.mutate(ctx, func(data map[string]string) error {
		delete(data, prefixPending+id)
		if rec != nil {
			data[prefixObject+string(rec.UID)] = string(raw)
		}
		return nil
	})
}

// Pending returns the operations without evidence of their end, in a stable order.
func (j *ConfigMapJournal) Pending(ctx context.Context) ([]Operation, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return nil, err
	}
	return decodeOps(cm.Data, prefixPending)
}

// Creates returns every CREATE the journal admitted, by operation ID, so an object that lost
// its labels is still recognised by its operation annotation.
func (j *ConfigMapJournal) Creates(ctx context.Context) (map[string]Operation, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return nil, err
	}
	ops, err := decodeOps(cm.Data, prefixCreate)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Operation, len(ops))
	for _, op := range ops {
		out[op.ID] = op
	}
	return out, nil
}

// Inventory returns the confirmed identities, by UID.
func (j *ConfigMapJournal) Inventory(ctx context.Context) (map[types.UID]Record, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return nil, err
	}
	out := map[types.UID]Record{}
	for k, v := range cm.Data {
		if !strings.HasPrefix(k, prefixObject) {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(v), &rec); err != nil {
			return nil, fmt.Errorf("journal: decode %s: %w", k, err)
		}
		out[rec.UID] = rec
	}
	return out, nil
}

// Value reads a named value the operator keeps across restarts (a recovery in progress).
func (j *ConfigMapJournal) Value(ctx context.Context, name string) (string, bool, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return "", false, err
	}
	v, ok := cm.Data[prefixState+name]
	return v, ok, nil
}

// SetValue writes a named value; an empty value removes it.
func (j *ConfigMapJournal) SetValue(ctx context.Context, name, value string) error {
	return j.mutate(ctx, func(data map[string]string) error {
		if value == "" {
			delete(data, prefixState+name)
		} else {
			data[prefixState+name] = value
		}
		return nil
	})
}

func decodeOps(data map[string]string, prefix string) ([]Operation, error) {
	var out []Operation
	for k, v := range data {
		if !strings.HasPrefix(k, prefix) {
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

func (j *ConfigMapJournal) read(ctx context.Context) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	err := j.Reader.Get(ctx, client.ObjectKey{Namespace: j.Namespace, Name: j.Name}, cm)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: %s/%s", ErrJournalMissing, j.Namespace, j.Name)
	}
	if err != nil {
		return nil, fmt.Errorf("journal: read %s/%s: %w", j.Namespace, j.Name, err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	return cm, nil
}

// mutate reads the journal, applies change and writes it back on condition that nobody wrote
// it in between. On a conflict it reads again and change decides again on what is stored
// now, so a condition change checks (the generation and its phase) always holds at the write.
func (j *ConfigMapJournal) mutate(ctx context.Context, change func(map[string]string) error) error {
	for attempt := 0; attempt < journalConflicts; attempt++ {
		cm, err := j.read(ctx)
		if err != nil {
			return err
		}
		if err := change(cm.Data); err != nil {
			return err
		}
		err = j.Client.Update(ctx, cm, client.FieldOwner(ManagerDeclarative))
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("journal: write %s/%s: %w", j.Namespace, j.Name, err)
		}
		return nil
	}
	return fmt.Errorf("journal: %s/%s changed under %d writes in a row", j.Namespace, j.Name, journalConflicts)
}
