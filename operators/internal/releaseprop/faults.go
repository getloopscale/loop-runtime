// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

// Errors the injector answers in place of the API server.
var (
	// ErrRefused is a write the injector failed before sending it.
	ErrRefused = errors.New("releaseprop: the write was refused before it was sent")
	// ErrAnswerLost is a write the injector sent and whose answer it lost.
	ErrAnswerLost = errors.New("releaseprop: the answer of the write was lost")
	// ErrCrashed is any request of an operator the injector stopped.
	ErrCrashed = errors.New("releaseprop: the operator crashed")
)

// Outcome is how a write the operator sent ended, as the operator could know it.
type Outcome string

const (
	// OutcomeNotSent: the write never reached the API server.
	OutcomeNotSent Outcome = "not-sent"
	// OutcomeStored: the API server answered 2xx.
	OutcomeStored Outcome = "stored"
	// OutcomeRefused: the API server answered with an error status.
	OutcomeRefused Outcome = "refused"
	// OutcomeUnknown: the write was sent and its answer never reached the operator.
	OutcomeUnknown Outcome = "unknown"
)

// Effect is one write the operator sent to the API server: the record every phase 4 piece
// leaves at the operator's single point of writes, its REST client. This is the provisional
// shape, until releaseapply declares its own with the same fields.
type Effect struct {
	// Verb is create, update, patch or delete.
	Verb        string
	GVR         schema.GroupVersionResource
	Subresource string
	Namespace   string
	Name        string
	// PreconditionUID and PreconditionRV are the UID and resourceVersion the write is
	// conditional on, empty when it carries none.
	PreconditionUID types.UID
	PreconditionRV  string
	// OwnerRoot is the OwnershipRoot the written object names as its owner, if any.
	OwnerRoot types.UID
	// ReleaseUID and Revision are the release the operator was applying.
	ReleaseUID types.UID
	Revision   int64
	// Attempt is the barrier's attempt ID, the request's Audit-ID.
	Attempt string
	Outcome Outcome
	// Code is the HTTP status of the answer, 0 when none reached the operator.
	Code int
}

func (e Effect) String() string {
	return fmt.Sprintf("%s %s %s/%s%s (precondition %s@%s, root %s, attempt %s): %s %d",
		e.Verb, e.GVR, e.Namespace, e.Name, suffix(e.Subresource), e.PreconditionUID, e.PreconditionRV, e.OwnerRoot, e.Attempt, e.Outcome, e.Code)
}

func suffix(sub string) string {
	if sub == "" {
		return ""
	}
	return "/" + sub
}

// Injector counts the writes of the operators that apply one release, injects the release's
// faults at their counts, and keeps the effect of every write. One injector serves every
// operator that works on the release: Operator gives each a transport of its own, and a crash
// stops only the operator it hit.
type Injector struct {
	mu      sync.Mutex
	faults  map[int]FaultKind
	fired   []Fault
	writes  int
	effects []Effect
	release types.UID
	rev     int64
}

// NewInjector injects faults into the writes of the operators that apply release revision of
// the release object releaseUID.
func NewInjector(releaseUID types.UID, revision int64, faults []Fault) *Injector {
	in := &Injector{faults: map[int]FaultKind{}, release: releaseUID, rev: revision}
	for _, f := range faults {
		in.faults[f.Write] = f.Kind
	}
	return in
}

// Fired returns the faults that hit a write so far.
func (in *Injector) Fired() []Fault {
	in.mu.Lock()
	defer in.mu.Unlock()
	return append([]Fault(nil), in.fired...)
}

// Effects returns the effects recorded so far, in the order the writes were sent.
func (in *Injector) Effects() []Effect {
	in.mu.Lock()
	defer in.mu.Unlock()
	return append([]Effect(nil), in.effects...)
}

// Writes is the number of writes counted so far.
func (in *Injector) Writes() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.writes
}

// Operator returns a copy of cfg for one operator: its requests go through the injector, and
// it stops at the first crash the injector hands it.
func (in *Injector) Operator(cfg *rest.Config) *rest.Config {
	out := rest.CopyConfig(cfg)
	op := &operator{}
	// Innermost, next to the connection: the wrappers cfg already has (the barrier's Audit-ID
	// among them) see the faults as the network's, and the injector sees their headers.
	previous := out.WrapTransport
	out.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		var next http.RoundTripper = &operatorTransport{in: in, op: op, next: rt}
		if previous != nil {
			next = previous(next)
		}
		return next
	}
	return out
}

// operator is the state every client of one operator shares: once it crashed, none of its
// clients reaches the API server.
type operator struct {
	mu   sync.Mutex
	dead bool
}

type operatorTransport struct {
	in   *Injector
	op   *operator
	next http.RoundTripper
}

// write reports whether a request writes: a dry run stores nothing.
func write(req *http.Request) bool {
	switch req.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return req.URL.Query().Get("dryRun") == ""
	}
	return false
}

func (t *operatorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.op.mu.Lock()
	dead := t.op.dead
	t.op.mu.Unlock()
	if dead {
		return nil, ErrCrashed
	}
	if !write(req) {
		return t.next.RoundTrip(req)
	}
	body, err := readBody(req)
	if err != nil {
		return nil, err
	}
	e := describe(req, body)
	in := t.in
	in.mu.Lock()
	in.writes++
	n := in.writes
	kind, hit := in.faults[n]
	if hit {
		in.fired = append(in.fired, Fault{Write: n, Kind: kind})
	}
	e.ReleaseUID, e.Revision = in.release, in.rev
	in.mu.Unlock()

	record := func(e Effect) {
		in.mu.Lock()
		in.effects = append(in.effects, e)
		in.mu.Unlock()
	}
	if hit && kind == FaultRefuse {
		e.Outcome = OutcomeNotSent
		record(e)
		return nil, ErrRefused
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		e.Outcome = OutcomeUnknown
		record(e)
		return nil, err
	}
	lost := hit && (kind == FaultLoseAnswer || kind == FaultCrashBeforeAnswer)
	if hit && kind != FaultLoseAnswer {
		t.op.mu.Lock()
		t.op.dead = true
		t.op.mu.Unlock()
	}
	if lost {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		e.Outcome = OutcomeUnknown
		record(e)
		if kind == FaultCrashBeforeAnswer {
			return nil, ErrCrashed
		}
		return nil, ErrAnswerLost
	}
	e.Code = resp.StatusCode
	e.Outcome = OutcomeStored
	if resp.StatusCode >= 300 {
		e.Outcome = OutcomeRefused
	}
	record(e)
	return resp, nil
}

func readBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("releaseprop: read the body of %s %s: %w", req.Method, req.URL.Path, err)
	}
	req.Body = io.NopCloser(bytes.NewReader(b))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	return b, nil
}

// describe reads the effect of a write from its request: the resource from the path, the
// preconditions and owner from the body.
func describe(req *http.Request, body []byte) Effect {
	e := Effect{Attempt: req.Header.Get("Audit-ID")}
	switch req.Method {
	case http.MethodPost:
		e.Verb = "create"
	case http.MethodPut:
		e.Verb = "update"
	case http.MethodPatch:
		e.Verb = "patch"
	case http.MethodDelete:
		e.Verb = "delete"
	}
	e.GVR, e.Namespace, e.Name, e.Subresource = parsePath(req.URL.Path)
	if e.Verb == "delete" {
		var opts metav1.DeleteOptions
		if json.Unmarshal(body, &opts) == nil && opts.Preconditions != nil {
			if opts.Preconditions.UID != nil {
				e.PreconditionUID = *opts.Preconditions.UID
			}
			if opts.Preconditions.ResourceVersion != nil {
				e.PreconditionRV = *opts.Preconditions.ResourceVersion
			}
		}
		return e
	}
	var obj struct {
		Metadata metav1.ObjectMeta `json:"metadata"`
	}
	if json.Unmarshal(body, &obj) != nil {
		return e
	}
	if e.Name == "" {
		e.Name = obj.Metadata.Name
	}
	e.PreconditionUID, e.PreconditionRV = obj.Metadata.UID, obj.Metadata.ResourceVersion
	for _, o := range obj.Metadata.OwnerReferences {
		if o.Kind == "OwnershipRoot" {
			e.OwnerRoot = o.UID
		}
	}
	return e
}

// parsePath reads the resource, namespace, name and subresource of a request path:
// /api/v1/... or /apis/<group>/<version>/..., then namespaces/<ns>/ for a namespaced resource.
func parsePath(path string) (gvr schema.GroupVersionResource, namespace, name, sub string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(parts) >= 2 && parts[0] == "api":
		gvr.Version, parts = parts[1], parts[2:]
	case len(parts) >= 3 && parts[0] == "apis":
		gvr.Group, gvr.Version, parts = parts[1], parts[2], parts[3:]
	default:
		return gvr, "", "", ""
	}
	if len(parts) >= 3 && parts[0] == "namespaces" {
		namespace, parts = parts[1], parts[2:]
	}
	if len(parts) > 0 {
		gvr.Resource = parts[0]
	}
	if len(parts) > 1 {
		name = parts[1]
	}
	if len(parts) > 2 {
		sub = parts[2]
	}
	if namespace == "" && gvr.Resource == "namespaces" && name != "" && sub == "" {
		return gvr, "", name, ""
	}
	return gvr, namespace, name, sub
}
