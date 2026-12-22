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

	"github.com/getloopscale/loop-runtime/operators/internal/createuid"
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
	// ErrNotOpen: the admission of a CREATE whose operation is not open (never begun,
	// aborted, ended, or admitted for another request), or that names another object.
	ErrNotOpen = errors.New("the CREATE's operation is not open")
	// ErrAdmitted: an abort of a CREATE the admission webhook already let through. The
	// operation stays open until the request's terminal evidence.
	ErrAdmitted = errors.New("the CREATE was admitted")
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
	prefixDiagnosis  = "diagnosis."
	prefixAdmitted   = "admitted."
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

// Diagnosis returns what was recorded about an open operation, when anything was.
func (j *ConfigMapJournal) Diagnosis(ctx context.Context, id string) (string, bool, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return "", false, err
	}
	v, ok := cm.Data[prefixDiagnosis+id]
	return v, ok, nil
}

// SetDiagnosis keeps what an open operation lacks, writing only when it changed.
func (j *ConfigMapJournal) SetDiagnosis(ctx context.Context, id, diagnosis string) error {
	if cur, ok, err := j.Diagnosis(ctx, id); err != nil || (ok && cur == diagnosis) {
		return err
	}
	return j.mutate(ctx, func(data map[string]string) error {
		if _, pending := data[prefixPending+id]; !pending {
			return nil
		}
		data[prefixDiagnosis+id] = diagnosis
		return nil
	})
}

// Admission is a CREATE request as the admission webhook sees it.
type Admission = createuid.Request

// Admit is the fence the admission webhook runs before it lets a CREATE through: one
// conditional update that moves the operation from open to admitted. It refuses (ErrNotOpen)
// an operation that is not pending, is not a CREATE, names another object, or was admitted
// for another object UID. The API server may call the webhook again for the same request,
// with the same object, so a second admission of the same UID is accepted.
//
// Admit and Abort race on the journal's resourceVersion: of the two, exactly one wins.
func (j *ConfigMapJournal) Admit(ctx context.Context, req Admission) error {
	return j.mutate(ctx, func(data map[string]string) error {
		raw, ok := data[prefixPending+req.Operation]
		if !ok {
			return fmt.Errorf("%w: operation %s is not pending", ErrNotOpen, req.Operation)
		}
		var op Operation
		if err := json.Unmarshal([]byte(raw), &op); err != nil {
			return fmt.Errorf("journal: decode %s: %w", req.Operation, err)
		}
		if op.Kind != OpCreate {
			return fmt.Errorf("%w: operation %s is a %s", ErrNotOpen, op.ID, op.Kind)
		}
		if op.Ref.GVK.Group != req.Group || op.Resource != req.Resource || op.Ref.Namespace != req.Namespace || op.Ref.Name != req.Name {
			return fmt.Errorf("%w: operation %s creates %s, the request creates %s %s/%s", ErrNotOpen, op.ID, op.Ref, req.Resource, req.Namespace, req.Name)
		}
		if req.UID == "" {
			return fmt.Errorf("%w: the request of operation %s names no object UID", ErrNotOpen, op.ID)
		}
		if prev, admitted := data[prefixAdmitted+op.ID]; admitted {
			if prev == string(req.UID) {
				return nil
			}
			return fmt.Errorf("%w: operation %s was admitted for object UID %s", ErrNotOpen, op.ID, prev)
		}
		data[prefixAdmitted+op.ID] = string(req.UID)
		return nil
	})
}

// Admitted reports whether the admission webhook let the CREATE of operation id through, and
// for which object UID.
func (j *ConfigMapJournal) Admitted(ctx context.Context, id string) (types.UID, bool, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return "", false, err
	}
	v, ok := cm.Data[prefixAdmitted+id]
	return types.UID(v), ok, nil
}

// Abort closes a pending CREATE as never applied, on condition that the admission webhook has
// not let it through: in the same conditional update that removes it, it checks the
// operation is not admitted (ErrAdmitted). Once aborted, a late request of the operation is
// refused at admission, so nothing it would store can appear. An operation no longer pending
// is left alone.
func (j *ConfigMapJournal) Abort(ctx context.Context, id string) error {
	return j.mutate(ctx, func(data map[string]string) error {
		raw, ok := data[prefixPending+id]
		if !ok {
			return nil
		}
		var op Operation
		if err := json.Unmarshal([]byte(raw), &op); err != nil {
			return fmt.Errorf("journal: decode %s: %w", id, err)
		}
		if op.Kind != OpCreate {
			return fmt.Errorf("journal: abort operation %s: only a CREATE is aborted, it is a %s", id, op.Kind)
		}
		if uid, admitted := data[prefixAdmitted+id]; admitted {
			return fmt.Errorf("%w: operation %s, object UID %s", ErrAdmitted, id, uid)
		}
		delete(data, prefixPending+id)
		delete(data, prefixCreate+id)
		delete(data, prefixDiagnosis+id)
		return nil
	})
}

// Issuance is what the owner expects cert-manager to issue for one of its Certificates: the
// Secret spec.secretName names. It is recorded when the operator applies the Certificate,
// before anything could be cleaned up, so the link outlives the Certificate. SecretUID is
// set once a Secret of that name is proven issued by cert-manager for this Certificate.
type Issuance struct {
	Namespace      string    `json:"namespace"`
	Certificate    string    `json:"certificate"`
	CertificateUID types.UID `json:"certificateUID"`
	SecretName     string    `json:"secretName"`
	SecretUID      types.UID `json:"secretUID,omitempty"`
}

// ErrIssuanceConflict: the Secret of an issuance was already bound to another UID.
var ErrIssuanceConflict = errors.New("the issuance is bound to another Secret")

func (i Issuance) key() string {
	return prefixDerived + string(i.CertificateUID) + "." + i.SecretName
}

// ExpectIssuance records iss unless it is recorded already. It writes nothing when it is.
func (j *ConfigMapJournal) ExpectIssuance(ctx context.Context, iss Issuance) error {
	iss.SecretUID = ""
	cm, err := j.read(ctx)
	if err != nil {
		return err
	}
	if _, ok := cm.Data[iss.key()]; ok {
		return nil
	}
	raw, err := json.Marshal(iss)
	if err != nil {
		return fmt.Errorf("journal: encode the issuance of %s: %w", iss.Certificate, err)
	}
	return j.mutate(ctx, func(data map[string]string) error {
		if _, ok := data[iss.key()]; !ok {
			data[iss.key()] = string(raw)
		}
		return nil
	})
}

// BindIssuance records the UID of the Secret proven issued for iss, on condition that the
// issuance is still bound to from (empty for the first binding): a concurrent binding is a
// conflict, never overwritten.
func (j *ConfigMapJournal) BindIssuance(ctx context.Context, iss Issuance, from, secret types.UID) error {
	return j.mutate(ctx, func(data map[string]string) error {
		raw, ok := data[iss.key()]
		if !ok {
			return fmt.Errorf("journal: no issuance of %s/%s for Certificate %s", iss.Namespace, iss.SecretName, iss.Certificate)
		}
		var cur Issuance
		if err := json.Unmarshal([]byte(raw), &cur); err != nil {
			return fmt.Errorf("journal: decode %s: %w", iss.key(), err)
		}
		if cur.SecretUID != from {
			return fmt.Errorf("%w: %s/%s is bound to %q, expected %q to bind %s", ErrIssuanceConflict, iss.Namespace, iss.SecretName, cur.SecretUID, from, secret)
		}
		cur.SecretUID = secret
		out, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		data[iss.key()] = string(out)
		return nil
	})
}

// ForgetIssuances drops issuances of namespace that are done; issuances of any other
// namespace are never touched, whatever the caller passes.
func (j *ConfigMapJournal) ForgetIssuances(ctx context.Context, namespace string, done []Issuance) error {
	return j.mutate(ctx, func(data map[string]string) error {
		for _, iss := range done {
			raw, ok := data[iss.key()]
			if !ok {
				continue
			}
			var cur Issuance
			if err := json.Unmarshal([]byte(raw), &cur); err != nil {
				return fmt.Errorf("journal: decode %s: %w", iss.key(), err)
			}
			if cur.Namespace == namespace {
				delete(data, iss.key())
			}
		}
		return nil
	})
}

// Issuances returns the recorded issuances of namespace.
func (j *ConfigMapJournal) Issuances(ctx context.Context, namespace string) ([]Issuance, error) {
	cm, err := j.read(ctx)
	if err != nil {
		return nil, err
	}
	var out []Issuance
	for k, v := range cm.Data {
		if !strings.HasPrefix(k, prefixDerived) {
			continue
		}
		var iss Issuance
		if err := json.Unmarshal([]byte(v), &iss); err != nil {
			return nil, fmt.Errorf("journal: decode %s: %w", k, err)
		}
		if iss.Namespace == namespace {
			out = append(out, iss)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].key() < out[b].key() })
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
		delete(data, prefixDiagnosis+id)
		delete(data, prefixAdmitted+id)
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
