// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package barrier keeps the writes of the cell operator from outliving the decision that sent
// them (B9 in the operator deploy design).
//
// Each environment has one administrative record: the generation of the operator allowed to
// write, the phase of the environment (Open, Closing, Deleted) and the writes admitted and not
// yet resolved. The admission webhook adds a write to the record in the same conditional
// update that reads the phase and the generation, so a write is admitted only while the
// environment is open and for the current generation, and once admitted it is on record.
// A pending write leaves the record only with evidence of that same attempt delivered to the
// operator (a terminal answer, a read of the UID it stored, a moved precondition or an audit
// event), again by a conditional update. An environment is deleted only with an Absence, the
// proof Verifier.Verify takes after the drain that every namespace of the environment is
// empty: a complete listing of every namespaced resource, and of every resource a write was
// admitted to, found nothing. A group that fails discovery, a listing that fails or comes in
// pages, makes the listing incomplete, and an incomplete listing proves nothing.
//
// The record is a ConfigMap of the platform namespace. Every write to it carries the
// resourceVersion it read, so two writers never overwrite each other.
package barrier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Phase is the lifecycle phase of an environment.
type Phase string

const (
	// PhaseOpen admits writes of the current generation.
	PhaseOpen Phase = "Open"
	// PhaseClosing admits nothing; the environment waits for its pending writes.
	PhaseClosing Phase = "Closing"
	// PhaseDeleted is final: the environment was closed with nothing pending.
	PhaseDeleted Phase = "Deleted"
)

// Verb is what an admitted write does.
type Verb string

const (
	VerbCreate Verb = "create"
	VerbUpdate Verb = "update"
)

// Attempt is one request of the operator, as the webhook admits it. The operator gives every
// request its own ID: it is the request's Audit-ID and part of its field manager (see
// FieldManager), so a retry of the same object is another attempt.
type Attempt struct {
	ID        string `json:"id"`
	Writer    string `json:"writer"`
	Verb      Verb   `json:"verb"`
	Group     string `json:"group"`
	Version   string `json:"version"`
	Resource  string `json:"resource"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Subresource is the subresource the write goes to: empty for the object itself, or
	// "status", the one subresource the barrier admits writes of.
	Subresource string `json:"subresource,omitempty"`
	Generation  int64  `json:"generation"`
	// UID is, for a CREATE, the UID the API server gave the object before admission: only the
	// object this attempt stores carries it. For an update, the UID of the object it changes.
	UID types.UID `json:"uid"`
	// ResourceVersion is, for an update, the version of the object the write is conditional
	// on. Empty for a CREATE.
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// Owners are the owner references of the object the attempt writes: a write that names an
	// owner adds a dependent to it.
	Owners []OwnerRef `json:"owners,omitempty"`
	// Routes are the Services the object the attempt writes routes to, when it is a route
	// (WebhookConfig.References): a write that names one may route to it.
	Routes []ServiceRef `json:"routes,omitempty"`
	// Controller marks the write of a controller the barrier fences in the namespaces of the
	// environments (cert-manager), as opposed to the operator's. Its ID is the admission
	// request's UID, and it is admitted for the record's current generation: a controller
	// sends no generation of its own.
	Controller bool `json:"controller,omitempty"`
	// System marks a controller attempt of a system creator (WebhookConfig.System): the
	// system creators' webhook admitted it, and its audit annotation carries that webhook's
	// name (SystemAuditAnnotation).
	System bool `json:"system,omitempty"`
}

// auditAnnotation is the key, in the audit event of a controller attempt's request, that
// names the attempt: the API server prefixes it with the name of the webhook that admitted it.
func (a Attempt) auditAnnotation() string {
	if a.System {
		return SystemAuditAnnotation(a.ID)
	}
	return ControllerAuditAnnotation(a.ID)
}

// ServiceRef is a reference of a route to a Kubernetes Service, in the namespace the
// reference resolves to. Provider is set for a reference by name to another provider's
// service (name@provider), whose namespace cannot be told.
type ServiceRef struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Provider  string `json:"provider,omitempty"`
}

// OwnerRef is an owner reference of the object an attempt writes.
type OwnerRef struct {
	APIVersion string    `json:"apiVersion"`
	Name       string    `json:"name"`
	UID        types.UID `json:"uid"`
}

// same reports whether b is the request a describes. No owners and an empty list of them
// are the same.
// cleanup says whether the attempt is the operator's CREATE of a namespace again for cleanup,
// the only cluster-scoped write on record.
func (a Attempt) cleanup() bool {
	return !a.Controller && a.Verb == VerbCreate && a.Group == "" && a.Resource == "namespaces" && a.Namespace == ""
}

func (a Attempt) same(b Attempt) bool {
	if len(a.Owners) == 0 && len(b.Owners) == 0 {
		a.Owners, b.Owners = nil, nil
	}
	return reflect.DeepEqual(a, b)
}

// Resource is a resource the operator wrote to, at the version it wrote through.
type Resource struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Resource string `json:"resource"`
}

// Record is the state of one environment.
type Record struct {
	Generation int64
	Phase      Phase
	// Pending holds the admitted writes without evidence of their end, by attempt ID.
	Pending map[string]Attempt
	// Settled holds, by attempt ID, the generation of the record when the operator settled
	// the admission chain's refusal of an attempt not on record (#1246). The barrier's own
	// write of that attempt may still land, its answer lost: Admit and AdmitCleanup refuse it
	// here. A new generation drops them all, since Admit refuses the attempts of an older one
	// anyway; the record of a closing environment keeps them until it goes.
	Settled map[string]int64
	// Namespaces are the namespaces of the environment, fixed when the record is opened.
	Namespaces []string
	// Released are the namespaces whose hold the operator released, after the drain and a
	// listing that found nothing left, each as <name>/<UID>: from then on that namespace may
	// go, and its 404 is no longer a premature one. A namespace created again under the name
	// has another UID, and the release is not its own.
	Released []string
	// Deleting are the namespaces the operator deletes, each as <name>/<UID>, put on record
	// once the environment is drained and before the DELETE: the cleanup admission admits the
	// operator's DELETE of a namespace with the environment's label only for a name and UID
	// listed here (#1786), so a namespace created again under the name is never taken for it.
	Deleting []string
	// AbsenceListing is the live listing of the namespaces with the environment's label that
	// the proof of absence took, put on record with the move to Deleted.
	AbsenceListing *AbsenceListing
	// Cleanup are the namespaces the operator may create again, gone without a release
	// and still holding what was stored under their name after they went (#1202): only to
	// delete them, so that the namespace controller collects it.
	Cleanup []string
	// Condemned are the objects the operator decided to delete, by UID (Writer.Delete): put on
	// record before the DELETE is sent, and dropped only once a read proves the UID gone. No
	// apply keeps an object whose UID is condemned (ErrCondemned).
	Condemned map[types.UID]Condemned
	// CondemnedGeneration is the generation of the last leader that knows condemnations, which
	// Condemn and Advance write. A leader of an operator from before them advances the record
	// and leaves the key as it is, so a record whose generation moved past it was led, since,
	// by one that may have kept a condemned object for a revision of its own: the next Advance
	// marks the condemnations untrusted instead of letting a finish delete that object. A
	// DELETE already sent across the rollback, or sent by a stale leader paused after its last
	// read of the record, can still land on an object that operator kept unchanged; no later
	// leader can recall it (DependentDelete.tla, OldLeader, which holds none in flight).
	CondemnedGeneration int64
	// Resources are every resource a write was ever admitted to, sorted. The record never
	// forgets one: they are the collections the end of the environment must list.
	Resources []Resource
	// Extra holds the keys other packages keep in the record (the roots of the environment),
	// so that their decisions and the barrier's share one version.
	Extra map[string]string
	// version is the resourceVersion the record was read at.
	version string
}

// Drained reports whether the environment is closing with nothing pending.
func (r Record) Drained() bool { return r.Phase == PhaseClosing && len(r.Pending) == 0 }

// GVRs returns the resources writes were admitted to.
func (r Record) GVRs() []schema.GroupVersionResource {
	out := make([]schema.GroupVersionResource, 0, len(r.Resources))
	for _, res := range r.Resources {
		out = append(out, schema.GroupVersionResource{Group: res.Group, Version: res.Version, Resource: res.Resource})
	}
	return out
}

// PendingIDs returns the IDs of the pending writes, sorted.
func (r Record) PendingIDs() []string {
	ids := make([]string, 0, len(r.Pending))
	for id := range r.Pending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Errors of the record. Each one refuses what was asked and changes nothing.
var (
	// ErrClosed: the environment is not open.
	ErrClosed = errors.New("the environment is not open")
	// ErrStaleGeneration: the attempt was sent by a generation that is no longer current.
	ErrStaleGeneration = errors.New("the attempt's generation is not the current one")
	// ErrEvidenceMismatch: the evidence is not about the pending attempt.
	ErrEvidenceMismatch = errors.New("the evidence is not about this attempt")
	// ErrNotDrained: the environment still has pending writes, or is not closing.
	ErrNotDrained = errors.New("the environment is not drained")
	// ErrNamespaceReplaced: a namespace of another UID holds a name whose deletion is on record:
	// it was created again under the name and is not the environment's.
	ErrNamespaceReplaced = errors.New("the namespace was created again under its name")
	// ErrOutsideEnvironment: the attempt writes outside the namespaces on the record.
	ErrOutsideEnvironment = errors.New("the attempt writes outside the environment")
	// ErrStaleProof: the proof of absence is missing, of another environment, or of a record
	// that changed since.
	ErrStaleProof = errors.New("the proof of absence does not hold for the record")
	// ErrSettledFull: the record holds as many settled attempts as it may (Store.MaxSettled).
	ErrSettledFull = errors.New("the record holds as many settled attempts as it may")
	// ErrSettled: the attempt's answer, a refusal of the admission chain, was settled before
	// the attempt was on record.
	ErrSettled = errors.New("the attempt was refused by the admission chain and settled")
)

const (
	keyGeneration = "generation"
	keyPhase      = "phase"
	keyNamespaces = "namespaces"
	keyResources  = "resources"
	keyReleased   = "released"
	keyCleanup    = "cleanup"
	keyDeleting   = "deleting"
	keyAbsence    = "absence-listing"
	// keyCondemnedGeneration is Record.CondemnedGeneration.
	keyCondemnedGeneration = "condemned-generation"
	pendingPrefix          = "pending."
	settledPrefix          = "settled."
	condemnedPrefix        = "condemned."
)

// AbsenceListing is what the proof's live list of the namespaces with the environment's label
// returned: the resourceVersion the API server answered at and how many namespaces it found,
// each of them on the environment's record. For a record that names no namespace it is the
// whole proof, and the count is 0.
type AbsenceListing struct {
	ResourceVersion string `json:"resourceVersion"`
	Namespaces      int    `json:"namespaces"`
}

func ownKey(k string) bool {
	return k == keyGeneration || k == keyPhase || k == keyNamespaces || k == keyResources || k == keyReleased || k == keyCleanup || k == keyDeleting || k == keyAbsence || k == keyCondemnedGeneration || strings.HasPrefix(k, pendingPrefix) || strings.HasPrefix(k, settledPrefix) || strings.HasPrefix(k, condemnedPrefix)
}

// Store keeps the records of the environments as ConfigMaps of one namespace. Reads go to the
// API server, never to a cache: a decision taken on a stale record would not be conditional
// on what it read.
type Store struct {
	Client    client.Client
	Namespace string
	// Admissible, when set, is asked about every attempt in the update that admits it, with
	// the record that update read: an error refuses the attempt. The roots of the environment
	// refuse here a dependent of a root that is no longer live.
	Admissible func(r Record, a Attempt) error
	// Exempt are the namespaces the cleanup admission is not sent CREATEs in, the list given
	// to CleanupWebhooks (ExemptNamespaces): no environment owns one, or a CREATE there in a
	// namespace created again for cleanup would go undecided. Open refuses to run without it.
	Exempt []string
	// MaxSettled bounds the settled attempts a record keeps, DefaultMaxSettled when zero. A
	// webhook that is down refuses every retry of the operator, each one a new attempt, and
	// only a new generation or the close drop what was settled: past the bound, Resolve fails
	// loudly instead of growing the record to the size etcd refuses, which would stop every
	// admission of the environment. The price: an attempt refused past the bound is not
	// settled, and should the barrier's late write of it land, it stays pending as before
	// #1246, reported by the release that waits on it.
	MaxSettled int
}

// DefaultMaxSettled is the settled attempts a record keeps by default: about 100 KiB of it,
// with the managed fields of each key.
const DefaultMaxSettled = 1000

func (s *Store) settledLimit() int {
	if s.MaxSettled > 0 {
		return s.MaxSettled
	}
	return DefaultMaxSettled
}

// Name is the ConfigMap that holds the record of an environment.
func Name(environment string) string { return "barrier-" + environment }

// Open creates the record of an environment for generation, open, with the namespaces the
// environment owns. An existing record is left as it is.
func (s *Store) Open(ctx context.Context, environment string, generation int64, namespaces ...string) error {
	// The records live in the platform namespace, which the barrier's registration leaves out:
	// an environment there would write past the barrier.
	if slices.Contains(namespaces, s.Namespace) {
		return fmt.Errorf("%w: %q holds the records and is not a namespace of %s", ErrOutsideEnvironment, s.Namespace, environment)
	}
	if len(s.Exempt) == 0 {
		return fmt.Errorf("barrier: the store opens no record without the exempt namespaces (ExemptNamespaces)")
	}
	for _, ns := range namespaces {
		if slices.Contains(s.Exempt, ns) {
			return fmt.Errorf("%w: the cleanup admission is not sent CREATEs in %q, which is no namespace of %s", ErrOutsideEnvironment, ns, environment)
		}
	}
	ns, err := json.Marshal(append([]string{}, namespaces...))
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: Name(environment)},
		Data: map[string]string{keyGeneration: strconv.FormatInt(generation, 10), keyPhase: string(PhaseOpen),
			keyNamespaces: string(ns), keyResources: "[]"},
	}
	if err := s.Client.Create(ctx, cm); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("open the record of %s: %w", environment, err)
	}
	return nil
}

// Get reads the record of an environment.
func (s *Store) Get(ctx context.Context, environment string) (Record, error) {
	return ReadRecord(ctx, s.Client, s.Namespace, environment)
}

// ReadRecord reads the record of an environment in namespace with a reader that cannot write
// it: the delivery agent's, which confirms a retirement on what the operator recorded. A missing
// record is an error apierrors.IsNotFound recognizes.
func ReadRecord(ctx context.Context, reader client.Reader, namespace, environment string) (Record, error) {
	cm := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: Name(environment)}, cm); err != nil {
		return Record{}, fmt.Errorf("read the record of %s: %w", environment, err)
	}
	return decode(cm)
}

func decode(cm *corev1.ConfigMap) (Record, error) {
	gen, err := strconv.ParseInt(cm.Data[keyGeneration], 10, 64)
	if err != nil {
		return Record{}, fmt.Errorf("record %s: generation %q: %w", cm.Name, cm.Data[keyGeneration], err)
	}
	r := Record{Generation: gen, Phase: Phase(cm.Data[keyPhase]), Pending: map[string]Attempt{}, Settled: map[string]int64{},
		Condemned: map[types.UID]Condemned{}, Extra: map[string]string{}, version: cm.ResourceVersion}
	for key, field := range map[string]any{keyNamespaces: &r.Namespaces, keyResources: &r.Resources, keyReleased: &r.Released, keyCleanup: &r.Cleanup, keyDeleting: &r.Deleting, keyAbsence: &r.AbsenceListing} {
		if v, ok := cm.Data[key]; ok {
			if err := json.Unmarshal([]byte(v), field); err != nil {
				return Record{}, fmt.Errorf("record %s: %s: %w", cm.Name, key, err)
			}
		}
	}
	switch r.Phase {
	case PhaseOpen, PhaseClosing, PhaseDeleted:
	default:
		return Record{}, fmt.Errorf("record %s: unknown phase %q", cm.Name, r.Phase)
	}
	if v, ok := cm.Data[keyCondemnedGeneration]; ok {
		if r.CondemnedGeneration, err = strconv.ParseInt(v, 10, 64); err != nil {
			return Record{}, fmt.Errorf("record %s: condemned generation %q: %w", cm.Name, v, err)
		}
	}
	for k, v := range cm.Data {
		if !ownKey(k) {
			r.Extra[k] = v
		}
		if uid, ok := strings.CutPrefix(k, condemnedPrefix); ok {
			var c Condemned
			if err := json.Unmarshal([]byte(v), &c); err != nil {
				return Record{}, fmt.Errorf("record %s: condemned %s: %w", cm.Name, uid, err)
			}
			if string(c.UID) != uid {
				return Record{}, fmt.Errorf("record %s: condemned key %s holds UID %s", cm.Name, uid, c.UID)
			}
			r.Condemned[c.UID] = c
			continue
		}
		if id, ok := strings.CutPrefix(k, settledPrefix); ok {
			g, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return Record{}, fmt.Errorf("record %s: settled %s: %w", cm.Name, id, err)
			}
			r.Settled[id] = g
			continue
		}
		id, ok := strings.CutPrefix(k, pendingPrefix)
		if !ok {
			continue
		}
		var a Attempt
		if err := json.Unmarshal([]byte(v), &a); err != nil {
			return Record{}, fmt.Errorf("record %s: pending %s: %w", cm.Name, id, err)
		}
		if a.ID != id {
			return Record{}, fmt.Errorf("record %s: pending key %s holds attempt %s", cm.Name, id, a.ID)
		}
		r.Pending[id] = a
	}
	return r, nil
}

// write stores r on condition that the record is still at the version r was read at. A
// conflict returns an error apierrors.IsConflict recognizes.
func (s *Store) write(ctx context.Context, environment string, r Record) error {
	_, err := s.writeVersion(ctx, environment, r)
	return err
}

// writeVersion is write, returning the record's version after the write.
func (s *Store) writeVersion(ctx context.Context, environment string, r Record) (string, error) {
	data := map[string]string{keyGeneration: strconv.FormatInt(r.Generation, 10), keyPhase: string(r.Phase)}
	for k, v := range r.Extra {
		if ownKey(k) {
			return "", fmt.Errorf("barrier: extra key %s is the barrier's own", k)
		}
		data[k] = v
	}
	for key, field := range map[string]any{keyNamespaces: r.Namespaces, keyResources: r.Resources, keyReleased: r.Released, keyCleanup: r.Cleanup, keyDeleting: r.Deleting} {
		if (key == keyReleased && len(r.Released) == 0) || (key == keyCleanup && len(r.Cleanup) == 0) || (key == keyDeleting && len(r.Deleting) == 0) {
			continue
		}
		b, err := json.Marshal(field)
		if err != nil {
			return "", err
		}
		data[key] = string(b)
	}
	if r.CondemnedGeneration != 0 {
		data[keyCondemnedGeneration] = strconv.FormatInt(r.CondemnedGeneration, 10)
	}
	if r.AbsenceListing != nil {
		b, err := json.Marshal(r.AbsenceListing)
		if err != nil {
			return "", err
		}
		data[keyAbsence] = string(b)
	}
	for id, a := range r.Pending {
		b, err := json.Marshal(a)
		if err != nil {
			return "", err
		}
		data[pendingPrefix+id] = string(b)
	}
	for id, g := range r.Settled {
		data[settledPrefix+id] = strconv.FormatInt(g, 10)
	}
	for uid, c := range r.Condemned {
		b, err := json.Marshal(c)
		if err != nil {
			return "", err
		}
		data[condemnedPrefix+string(uid)] = string(b)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: Name(environment), ResourceVersion: r.version},
		Data:       data,
	}
	if r.version == "" {
		return "", errors.New("barrier: a record is written only after it was read")
	}
	if err := s.Client.Update(ctx, cm); err != nil {
		return "", err
	}
	return cm.ResourceVersion, nil
}

// change reads the record, lets decide compute the next one from it, and writes it on
// condition that nothing changed since the read. On a conflict it reads again and decides
// again, so every decision is taken on the record it replaces. decide returning an error
// stops without writing.
func (s *Store) change(ctx context.Context, environment string, decide func(*Record) (bool, error)) error {
	for {
		r, err := s.Get(ctx, environment)
		if err != nil {
			return err
		}
		write, err := decide(&r)
		if err != nil || !write {
			return err
		}
		err = s.write(ctx, environment, r)
		if apierrors.IsConflict(err) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("write the record of %s: %w", environment, err)
		}
		return nil
	}
}

// ChangeExtra lets the packages that keep keys in the record change them: decide sees a copy
// of the record and changes only extra, and the write is conditional on the version it read,
// retried on a conflict. The barrier's own state is written as it was read.
func (s *Store) ChangeExtra(ctx context.Context, environment string, decide func(r Record, extra map[string]string) (bool, error)) error {
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		extra := maps.Clone(r.Extra)
		write, err := decide(r.copy(), extra)
		if err != nil || !write {
			return false, err
		}
		r.Extra = extra
		return true, nil
	})
}

// CommitExtra writes extra on condition that the record is still at the version read was
// read at, without retrying: a conflict returns an error apierrors.IsConflict recognizes, and
// the caller's decision does not hold any more. Only extra comes from the caller.
func (s *Store) CommitExtra(ctx context.Context, environment string, read Record, extra map[string]string) error {
	r, err := s.Get(ctx, environment)
	if err != nil {
		return err
	}
	if r.version != read.version {
		return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, Name(environment), fmt.Errorf("the record is at %s, the decision read %s", r.version, read.version))
	}
	r.Extra = maps.Clone(extra)
	return s.write(ctx, environment, r)
}

// copy returns a copy of r that shares nothing with it.
func (r Record) copy() Record {
	c := r
	c.Pending = maps.Clone(r.Pending)
	c.Settled = maps.Clone(r.Settled)
	c.Condemned = maps.Clone(r.Condemned)
	for id, a := range c.Pending {
		a.Owners = slices.Clone(a.Owners)
		a.Routes = slices.Clone(a.Routes)
		c.Pending[id] = a
	}
	c.Namespaces = slices.Clone(r.Namespaces)
	c.Released = slices.Clone(r.Released)
	c.Cleanup = slices.Clone(r.Cleanup)
	c.Deleting = slices.Clone(r.Deleting)
	if r.AbsenceListing != nil {
		l := *r.AbsenceListing
		c.AbsenceListing = &l
	}
	c.Resources = slices.Clone(r.Resources)
	c.Extra = maps.Clone(r.Extra)
	return c
}

// Admit puts the attempt on record, on condition that the environment is open, the attempt's
// generation is the current one (a controller's attempt has none of its own) and Admissible,
// if set, accepts it, all on the record read by the update that adds it.
func (s *Store) Admit(ctx context.Context, environment string, a Attempt) error {
	if a.ID == "" {
		return errors.New("barrier: an attempt needs an ID")
	}
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if r.Phase != PhaseOpen {
			return false, fmt.Errorf("%w: %s is %s", ErrClosed, environment, r.Phase)
		}
		if !a.Controller && a.Generation != r.Generation {
			return false, fmt.Errorf("%w: attempt of generation %d, current %d", ErrStaleGeneration, a.Generation, r.Generation)
		}
		// The proof of absence lists only the namespaces on record: a write anywhere else
		// (another namespace, or a cluster-scoped object) would never be looked for.
		if !slices.Contains(r.Namespaces, a.Namespace) {
			return false, fmt.Errorf("%w: %q is not a namespace of %s", ErrOutsideEnvironment, a.Namespace, environment)
		}
		if s.Admissible != nil {
			if err := s.Admissible(r.copy(), a); err != nil {
				return false, err
			}
		}
		if _, ok := r.Settled[a.ID]; ok {
			return false, fmt.Errorf("%w: attempt %s", ErrSettled, a.ID)
		}
		if prev, ok := r.Pending[a.ID]; ok {
			if prev.same(a) {
				return false, nil
			}
			return false, fmt.Errorf("barrier: attempt %s is already on record for another request", a.ID)
		}
		r.Pending[a.ID] = a
		res := Resource{Group: a.Group, Version: a.Version, Resource: a.Resource}
		if !slices.Contains(r.Resources, res) {
			r.Resources = append(r.Resources, res)
			sort.Slice(r.Resources, func(i, j int) bool {
				x, y := r.Resources[i], r.Resources[j]
				return x.Group+"/"+x.Version+"/"+x.Resource < y.Group+"/"+y.Version+"/"+y.Resource
			})
		}
		return true, nil
	})
}

// Advance makes generation the current one: attempts of older generations are refused from
// the moment the update lands.
func (s *Store) Advance(ctx context.Context, environment string, generation int64) error {
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if generation <= r.Generation {
			return false, fmt.Errorf("barrier: generation %d is not after %d", generation, r.Generation)
		}
		if len(r.Condemned) > 0 && r.CondemnedGeneration != r.Generation {
			// A leader that ignores condemnations led since the last that knows them: it may
			// have kept any of the objects for a revision of its own. Each condemnation stays
			// on record, untrusted: a deletion already under way is still waited for, and no
			// DELETE is sent again (Writer.FinishCondemned).
			for uid, c := range r.Condemned {
				c.Untrusted = true
				r.Condemned[uid] = c
			}
		}
		r.Generation = generation
		r.CondemnedGeneration = generation
		// Admit refuses an attempt of an older generation on its generation from now on: what
		// was settled in an open record no longer needs a word of its own. AdmitCleanup, the
		// only admission of a closing record, has no generation, and keeps needing it.
		if r.Phase == PhaseOpen {
			clear(r.Settled)
		}
		return true, nil
	})
}

// Close moves the environment from Open to Closing. From the moment the update lands, the
// webhook admits nothing more for it. Closing a closing environment changes nothing.
func (s *Store) Close(ctx context.Context, environment string) error {
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		switch r.Phase {
		case PhaseOpen:
			r.Phase = PhaseClosing
			// Admit refuses every attempt by the phase from now on, and the cleanup CREATEs,
			// the only admissions of a closing record, come after this: the bound of the
			// settlements is theirs alone.
			clear(r.Settled)
			return true, nil
		case PhaseClosing:
			return false, nil
		default:
			return false, fmt.Errorf("%w: %s is %s", ErrClosed, environment, r.Phase)
		}
	})
}

// MarkCleanup puts on record that the operator creates namespace again for cleanup, on
// condition that the environment is drained and namespace is one of its own. Marking it again
// changes nothing.
func (s *Store) MarkCleanup(ctx context.Context, environment, namespace string) error {
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if err := r.cleanable(environment, namespace); err != nil {
			return false, err
		}
		if slices.Contains(r.Cleanup, namespace) {
			return false, nil
		}
		r.Cleanup = append(r.Cleanup, namespace)
		sort.Strings(r.Cleanup)
		return true, nil
	})
}

// AdmitCleanup puts the operator's CREATE of a namespace again for cleanup on record as a
// pending attempt, on condition that the environment is drained and the namespace is one of
// its own marked for cleanup, all on the record read by the update that adds it. Until the
// attempt ends, the record is not drained: no other CREATE of it is admitted, and the
// environment cannot be marked deleted with this one still able to land (#1236).
func (s *Store) AdmitCleanup(ctx context.Context, environment string, a Attempt) error {
	if a.ID == "" {
		return errors.New("barrier: an attempt needs an ID")
	}
	if a.Verb != VerbCreate || a.Group != "" || a.Resource != "namespaces" || a.Namespace != "" {
		return fmt.Errorf("barrier: the cleanup admits the CREATE of a namespace, not %s of %s %s/%s", a.Verb, a.Resource, a.Namespace, a.Name)
	}
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if _, ok := r.Settled[a.ID]; ok {
			return false, fmt.Errorf("%w: attempt %s", ErrSettled, a.ID)
		}
		if prev, ok := r.Pending[a.ID]; ok {
			if prev.same(a) {
				return false, nil
			}
			return false, fmt.Errorf("barrier: attempt %s is already on record for another request", a.ID)
		}
		if err := r.cleanable(environment, a.Name); err != nil {
			return false, err
		}
		if !slices.Contains(r.Cleanup, a.Name) {
			return false, fmt.Errorf("%w: namespace %s is not marked for cleanup on the record of %s", ErrOutsideEnvironment, a.Name, environment)
		}
		r.Pending[a.ID] = a
		return true, nil
	})
}

// cleanable says why namespace may not be created again for cleanup, if it may not.
func (r Record) cleanable(environment, namespace string) error {
	if !r.Drained() {
		return fmt.Errorf("%w: %s is %s with %d pending", ErrNotDrained, environment, r.Phase, len(r.Pending))
	}
	if !slices.Contains(r.Namespaces, namespace) {
		return fmt.Errorf("%w: %s is not a namespace of %s", ErrOutsideEnvironment, namespace, environment)
	}
	return nil
}

// ReleasedUID returns the UID of the namespace whose release is on record under name, if any.
func (r Record) ReleasedUID(name string) (types.UID, bool) {
	for _, e := range r.Released {
		if n, uid, ok := strings.Cut(e, "/"); ok && n == name {
			return types.UID(uid), true
		}
	}
	return "", false
}

// MarkReleased puts on record that the hold of namespace, of UID uid, is released, on
// condition that the environment is drained and namespace is one of its own. Releasing it
// again changes nothing; a release of another namespace of the same name is refused.
func (s *Store) MarkReleased(ctx context.Context, environment, namespace string, uid types.UID) error {
	if uid == "" {
		return errors.New("barrier: a release needs the namespace's UID")
	}
	return s.change(ctx, environment, release(environment, namespace, uid))
}

// release is the decision of MarkReleased.
func release(environment, namespace string, uid types.UID) func(*Record) (bool, error) {
	return func(r *Record) (bool, error) {
		if !r.Drained() {
			return false, fmt.Errorf("%w: %s is %s with %d pending", ErrNotDrained, environment, r.Phase, len(r.Pending))
		}
		if !slices.Contains(r.Namespaces, namespace) {
			return false, fmt.Errorf("%w: %s is not a namespace of %s", ErrOutsideEnvironment, namespace, environment)
		}
		if held, ok := r.ReleasedUID(namespace); ok {
			if held == uid {
				return false, nil
			}
			return false, fmt.Errorf("%w: the release of %s is on record for UID %s, not %s", ErrNotAbsent, namespace, held, uid)
		}
		r.Released = append(r.Released, namespace+"/"+string(uid))
		sort.Strings(r.Released)
		return true, nil
	}
}

// MarkDeleting puts on record that the operator deletes namespace, of UID uid, on condition
// that the environment is drained and namespace is one of its own: the cleanup admission
// admits the DELETE only for a name and UID on record. Marking it again changes nothing; a
// namespace of the same name and another UID is refused, since the one marked may still be
// terminating and the other is not the environment's.
func (s *Store) MarkDeleting(ctx context.Context, environment, namespace string, uid types.UID) error {
	if uid == "" {
		return errors.New("barrier: a deletion needs the namespace's UID")
	}
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		if !r.Drained() {
			return false, fmt.Errorf("%w: %s is %s with %d pending", ErrNotDrained, environment, r.Phase, len(r.Pending))
		}
		if !slices.Contains(r.Namespaces, namespace) {
			return false, fmt.Errorf("%w: %s is not a namespace of %s", ErrOutsideEnvironment, namespace, environment)
		}
		if marked, ok := r.DeletingUID(namespace); ok {
			if marked == uid {
				return false, nil
			}
			return false, fmt.Errorf("%w: the deletion of %s is on record for UID %s, not %s", ErrNamespaceReplaced, namespace, marked, uid)
		}
		r.Deleting = append(r.Deleting, namespace+"/"+string(uid))
		sort.Strings(r.Deleting)
		return true, nil
	})
}

// DeletingUID returns the UID the deletion of namespace is on record for.
func (r Record) DeletingUID(namespace string) (types.UID, bool) {
	for _, d := range r.Deleting {
		if name, uid, ok := strings.Cut(d, "/"); ok && name == namespace {
			return types.UID(uid), true
		}
	}
	return "", false
}

// markReleasedAt is MarkReleased for a proof pass: on condition that the record is still at
// version, the one the pass read, and with no retry. It returns the record's version after
// the release, so the pass goes on knowing that only its own write changed the record.
func (s *Store) markReleasedAt(ctx context.Context, environment, namespace string, uid types.UID, version string) (string, error) {
	if uid == "" {
		return "", errors.New("barrier: a release needs the namespace's UID")
	}
	r, err := s.Get(ctx, environment)
	if err != nil {
		return "", err
	}
	if r.version != version {
		return "", fmt.Errorf("%w: the record of %s changed during the proof, from version %s to %s", ErrNotAbsent, environment, version, r.version)
	}
	write, err := release(environment, namespace, uid)(&r)
	if err != nil || !write {
		return version, err
	}
	next, err := s.writeVersion(ctx, environment, r)
	if apierrors.IsConflict(err) {
		return "", fmt.Errorf("%w: the record of %s changed during the proof", ErrNotAbsent, environment)
	}
	if err != nil {
		return "", fmt.Errorf("write the record of %s: %w", environment, err)
	}
	return next, nil
}

// MarkDeleted moves an environment to Deleted with the proof that its namespaces are empty.
// The proof must be of this environment and of the record as it is now: the write is
// conditional on the version the proof was taken on, so any change since (an admission, a
// resolution, a change of the roots) refuses it, and the caller proves again.
func (s *Store) MarkDeleted(ctx context.Context, proof Absence) error {
	r, err := s.Get(ctx, proof.environment)
	if err != nil {
		return err
	}
	if r.Phase == PhaseDeleted {
		return nil
	}
	// The proof was taken on a drained record; the same version is the same record.
	if r.version != proof.version {
		return fmt.Errorf("%w: proof of version %s, the record is at %s", ErrStaleProof, proof.version, r.version)
	}
	r.Phase = PhaseDeleted
	listing := proof.listing
	r.AbsenceListing = &listing
	err = s.write(ctx, proof.environment, r)
	if apierrors.IsConflict(err) {
		return fmt.Errorf("%w: the record of %s changed during the deletion", ErrStaleProof, proof.environment)
	}
	return err
}

// Resolve removes a pending attempt from the record, on evidence of that same attempt's end.
// An attempt no longer on record (resolved before, or never admitted) changes nothing, but
// for the operator's answer that the admission chain refused it: the barrier may have
// recorded it with its answer lost, its write not landed yet. That write would then hold an
// attempt no later evidence ends, so the record keeps the attempt as settled, and the
// admission refuses it (#1246). The write is conditional like every other: a write of the
// barrier that read the record before lands first, and the attempt is resolved on the read
// again, or the barrier's reads again and is refused.
func (s *Store) Resolve(ctx context.Context, environment string, ev Evidence) error {
	return s.change(ctx, environment, func(r *Record) (bool, error) {
		a, ok := r.Pending[ev.Attempt]
		if !ok {
			if ev.Kind != EvidenceAnswer || !ev.Admission {
				return false, nil
			}
			if _, done := r.Settled[ev.Attempt]; done {
				return false, nil
			}
			if len(r.Settled) >= s.settledLimit() {
				return false, fmt.Errorf("%w: %d attempts of %s are settled in generation %d", ErrSettledFull, len(r.Settled), environment, r.Generation)
			}
			r.Settled[ev.Attempt] = r.Generation
			return true, nil
		}
		if err := ev.about(a); err != nil {
			return false, err
		}
		delete(r.Pending, ev.Attempt)
		return true, nil
	})
}
