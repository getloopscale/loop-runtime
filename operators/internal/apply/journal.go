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
	// ErrProtected: a DELETE of an object that a revision still served holds in its
	// inventory.
	ErrProtected = errors.New("the object is in the inventory of a revision still served")
	// ErrDeletePending: an object cannot be protected while a DELETE of it is in flight; it
	// is protected once the DELETE has drained and the object has been read again.
	ErrDeletePending = errors.New("a DELETE of the object is in flight")
	// ErrUnauthorizedRevision: the revision was not authorized by the controller.
	ErrUnauthorizedRevision = errors.New("the revision is not the one the controller authorized")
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
	prefixServed     = "protect."
	prefixDerived    = "derived."
	keyRevision      = "revision"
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
		// The revision the controller authorized is the only one that writes: an older
		// writer is stale, a newer one was never authorized. Begin never moves it.
		current, err := revisionOf(data)
		if err != nil {
			return err
		}
		if op.Revision < current {
			return fmt.Errorf("%w: a %s of %s by revision %d, the journal is at %d", ErrStaleRevision, op.Kind, op.Ref, op.Revision, current)
		}
		if op.Revision > current {
			return fmt.Errorf("%w: a %s of %s by revision %d, the controller authorized %d", ErrUnauthorizedRevision, op.Kind, op.Ref, op.Revision, current)
		}
		if op.Kind == OpDelete {
			served, err := servedOf(data)
			if err != nil {
				return err
			}
			if p, ok := served[op.Ref.UID]; ok {
				return fmt.Errorf("%w: %s (UID %s) is protected as %s", ErrProtected, op.Ref, op.Ref.UID, p)
			}
		}
		data[prefixPending+op.ID] = string(raw)
		if op.Kind == OpCreate {
			data[prefixCreate+op.ID] = string(raw)
		}
		return nil
	})
}

// ProtectionRole names why a revision's objects must not be deleted.
type ProtectionRole string

const (
	// ProtectActive: the revision the cell runs.
	ProtectActive ProtectionRole = "active"
	// ProtectServed: a revision that still receives traffic (the stable side of a canary).
	ProtectServed ProtectionRole = "served"
	// ProtectCandidate: the revision being rolled out.
	ProtectCandidate ProtectionRole = "candidate"
	// ProtectCompensation: what a rollback would go back to.
	ProtectCompensation ProtectionRole = "compensation"
)

// Protection is one recorded inventory: the role, the revision and the UIDs it needs.
type Protection struct {
	Role     ProtectionRole
	Revision int64
}

func (p Protection) String() string { return fmt.Sprintf("%s of revision %d", p.Role, p.Revision) }

func protectionKey(role ProtectionRole, revision int64) string {
	return prefixServed + string(role) + "." + strconv.FormatInt(revision, 10)
}

// Serve records the inventory a revision needs in a role. While it is recorded, Begin refuses
// a DELETE of any of its objects, by any writer, in the same conditional update that admits
// the DELETE; the protected set is the union of every recorded role and revision.
func (j *ConfigMapJournal) Serve(ctx context.Context, generation, revision int64, role ProtectionRole, uids []types.UID) error {
	raw, err := json.Marshal(uids)
	if err != nil {
		return fmt.Errorf("journal: encode the %s inventory of revision %d: %w", role, revision, err)
	}
	return j.mutate(ctx, func(data map[string]string) error {
		if err := authorizedFor(data, generation, revision); err != nil {
			return fmt.Errorf("protect the %s inventory of revision %d: %w", role, revision, err)
		}
		// A DELETE that began before this protection could still land: the protection waits
		// until it drained and the object was read again.
		want := map[types.UID]bool{}
		for _, uid := range uids {
			want[uid] = true
		}
		for k, v := range data {
			if !strings.HasPrefix(k, prefixPending) {
				continue
			}
			var op Operation
			if err := json.Unmarshal([]byte(v), &op); err != nil {
				return fmt.Errorf("journal: decode %s: %w", k, err)
			}
			if op.Kind == OpDelete && want[op.Ref.UID] {
				return fmt.Errorf("%w: %s (UID %s), operation %s", ErrDeletePending, op.Ref, op.Ref.UID, op.ID)
			}
		}
		data[protectionKey(role, revision)] = string(raw)
		return nil
	})
}

// authorizedFor checks a protection names the journal's generation and a revision the
// controller authorized (the one in force, or an older one still protected).
func authorizedFor(data map[string]string, generation, revision int64) error {
	st, err := stateOf(data)
	if err != nil {
		return err
	}
	if st.Generation != generation {
		return fmt.Errorf("%w: generation %d, journal holds %d", ErrStaleGeneration, generation, st.Generation)
	}
	current, err := revisionOf(data)
	if err != nil {
		return err
	}
	if revision > current {
		return fmt.Errorf("%w: revision %d, the controller authorized %d", ErrUnauthorizedRevision, revision, current)
	}
	return nil
}

// Retire removes the inventory a revision needed in a role.
func (j *ConfigMapJournal) Retire(ctx context.Context, generation, revision int64, role ProtectionRole) error {
	return j.mutate(ctx, func(data map[string]string) error {
		if err := authorizedFor(data, generation, revision); err != nil {
			return fmt.Errorf("retire the %s inventory of revision %d: %w", role, revision, err)
		}
		delete(data, protectionKey(role, revision))
		return nil
	})
}

// Authorize makes revision the one that writes, for generation. Only the controller calls
// it, once it decided the revision; it never goes back.
func (j *ConfigMapJournal) Authorize(ctx context.Context, generation, revision int64) error {
	return j.mutate(ctx, func(data map[string]string) error {
		st, err := stateOf(data)
		if err != nil {
			return err
		}
		if st.Generation != generation {
			return fmt.Errorf("%w: authorize revision %d of generation %d, journal holds %d", ErrStaleGeneration, revision, generation, st.Generation)
		}
		current, err := revisionOf(data)
		if err != nil {
			return err
		}
		if revision < current {
			return fmt.Errorf("%w: authorize revision %d, the journal is at %d", ErrStaleRevision, revision, current)
		}
		data[keyRevision] = strconv.FormatInt(revision, 10)
		return nil
	})
}

// Served returns the union of the recorded inventories, by UID.
func (j *ConfigMapJournal) Served(ctx context.Context) (map[types.UID]Protection, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return nil, err
	}
	return servedOf(cm.Data)
}

func servedOf(data map[string]string) (map[types.UID]Protection, error) {
	out := map[types.UID]Protection{}
	for k, v := range data {
		if !strings.HasPrefix(k, prefixServed) {
			continue
		}
		role, revText, ok := strings.Cut(strings.TrimPrefix(k, prefixServed), ".")
		if !ok {
			return nil, fmt.Errorf("journal: %s names no role and revision", k)
		}
		rev, err := strconv.ParseInt(revText, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("journal: %s: %w", k, err)
		}
		var uids []types.UID
		if err := json.Unmarshal([]byte(v), &uids); err != nil {
			return nil, fmt.Errorf("journal: decode %s: %w", k, err)
		}
		for _, uid := range uids {
			out[uid] = Protection{Role: ProtectionRole(role), Revision: rev}
		}
	}
	return out, nil
}

func revisionOf(data map[string]string) (int64, error) {
	v, ok := data[keyRevision]
	if !ok {
		return 0, nil
	}
	rev, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("journal: revision %q: %w", v, err)
	}
	return rev, nil
}

// Derived is an object a controller produced from one of the owner's objects, recorded
// while the link between them could be read, so it is still known after the link is gone
// (the Secret cert-manager issued for a Certificate, which carries no owner reference).
type Derived struct {
	Ref    ObjectRef `json:"ref"`
	Parent types.UID `json:"parent"`
}

// RecordDerived records derived objects not yet recorded.
func (j *ConfigMapJournal) RecordDerived(ctx context.Context, derived []Derived) error {
	return j.mutate(ctx, func(data map[string]string) error {
		for _, d := range derived {
			raw, err := json.Marshal(d)
			if err != nil {
				return fmt.Errorf("journal: encode %s: %w", d.Ref, err)
			}
			data[prefixDerived+string(d.Ref.UID)] = string(raw)
		}
		return nil
	})
}

// ForgetDerived removes the records of derived objects confirmed gone.
func (j *ConfigMapJournal) ForgetDerived(ctx context.Context, uids []types.UID) error {
	return j.mutate(ctx, func(data map[string]string) error {
		for _, uid := range uids {
			delete(data, prefixDerived+string(uid))
		}
		return nil
	})
}

// DerivedObjects returns the recorded derived objects, by UID.
func (j *ConfigMapJournal) DerivedObjects(ctx context.Context) (map[types.UID]Derived, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return nil, err
	}
	out := map[types.UID]Derived{}
	for k, v := range cm.Data {
		if !strings.HasPrefix(k, prefixDerived) {
			continue
		}
		var d Derived
		if err := json.Unmarshal([]byte(v), &d); err != nil {
			return nil, fmt.Errorf("journal: decode %s: %w", k, err)
		}
		out[d.Ref.UID] = d
	}
	return out, nil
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
