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
	"sync"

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

// Injector counts the writes of the operators that apply one release and injects the
// release's faults at their counts. One injector serves every operator that works on the
// release: Operator gives each a transport of its own, and a crash stops only the operator it
// hit. The effects of the writes are the operator's own effect log's (releaseapply.Effect):
// the injector sits under it, next to the connection, so the log sees each fault as the
// network's.
type Injector struct {
	mu     sync.Mutex
	faults map[int]FaultKind
	fired  []Fault
	// lost are the Audit-IDs of the writes whose answer the injector took away.
	lost   []string
	writes int
	sent   []string
}

// NewInjector injects faults into the writes of the operators that apply one release.
func NewInjector(faults []Fault) *Injector {
	in := &Injector{faults: map[int]FaultKind{}}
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

// Trace returns the writes the injector counted, numbered as the faults count them, each with
// the fault that hit it: what a failure needs to be read without a replay.
func (in *Injector) Trace() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return append([]string(nil), in.sent...)
}

// Lost returns the Audit-IDs of the writes the injector sent and whose answer it took away:
// the operator's effect log must hold each one as indeterminate.
func (in *Injector) Lost() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return append([]string(nil), in.lost...)
}

// Writes is the number of writes counted so far.
func (in *Injector) Writes() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.writes
}

// Operator returns a copy of cfg for one operator, whose requests go through the injector,
// which stops it at the first crash it hands it. cfg must carry no transport wrapper yet: the
// injector must be the innermost one, under the effect log and the barrier's Audit-IDs, which
// the caller adds to the copy after it (releaseapply.RecordEffects, then
// barrier.SendAuditIDs).
func (in *Injector) Operator(cfg *rest.Config) (*rest.Config, error) {
	if cfg.WrapTransport != nil {
		return nil, errors.New("releaseprop: the operator's config already wraps its transport; the injector goes first")
	}
	out := rest.CopyConfig(cfg)
	op := &operator{}
	out.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return &operatorTransport{in: in, op: op, next: rt}
	}
	return out, nil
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
// write reports whether req may store something: a mutating request that is no dry run. A
// DELETE carries its dry run in the DeleteOptions of its body, the others in the query.
func write(req *http.Request) (bool, error) {
	switch req.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		return req.URL.Query().Get("dryRun") == "", nil
	case http.MethodDelete:
		if req.URL.Query().Get("dryRun") != "" {
			return false, nil
		}
		if req.Body == nil || req.Body == http.NoBody {
			return true, nil
		}
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return false, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		var opts struct {
			DryRun []string `json:"dryRun"`
		}
		if json.Unmarshal(body, &opts) == nil && len(opts.DryRun) > 0 {
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

func (t *operatorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.op.mu.Lock()
	dead := t.op.dead
	t.op.mu.Unlock()
	if dead {
		return nil, ErrCrashed
	}
	counted, err := write(req)
	if err != nil {
		return nil, err
	}
	if !counted {
		return t.next.RoundTrip(req)
	}
	in := t.in
	in.mu.Lock()
	in.writes++
	n := in.writes
	kind, hit := in.faults[n]
	line := fmt.Sprintf("%d. %s %s", n, req.Method, req.URL.Path)
	if hit {
		in.fired = append(in.fired, Fault{Write: n, Kind: kind})
		line += " <- " + string(kind)
	}
	in.sent = append(in.sent, line)
	in.mu.Unlock()
	if !hit {
		return t.next.RoundTrip(req)
	}
	if kind == FaultRefuse {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrRefused
	}
	resp, err := t.next.RoundTrip(req)
	if kind != FaultLoseAnswer {
		t.op.mu.Lock()
		t.op.dead = true
		t.op.mu.Unlock()
	}
	if err != nil || kind == FaultCrashAfterAnswer {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	in.mu.Lock()
	in.lost = append(in.lost, req.Header.Get("Audit-ID"))
	in.mu.Unlock()
	if kind == FaultCrashBeforeAnswer {
		return nil, ErrCrashed
	}
	return nil, ErrAnswerLost
}
