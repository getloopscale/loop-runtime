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

// Operator returns a config for one operator, built from cfg, whose writes meet the
// injector's faults on the wire and which stops at the first crash the injector hands it.
//
// The faults sit at the connection, as the config's own Transport (with cfg's TLS, credentials
// and impersonation inside it): under every wrapper, the effect log of releaseapply among
// them, so the log sees a fault as the network's, a lost answer as no answer. The crash gate
// sits above them all, as the first wrapper: an operator that crashed sends nothing, and its
// requests never reach the log. cfg must carry no wrapper and no Transport of its own.
func (in *Injector) Operator(cfg *rest.Config) (*rest.Config, error) {
	if cfg.WrapTransport != nil || cfg.Transport != nil {
		return nil, errors.New("releaseprop: the operator's config already has a transport of its own; the injector builds it")
	}
	wire, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("releaseprop: the operator's transport: %w", err)
	}
	op := &operator{}
	out := rest.CopyConfig(cfg)
	// What the wire transport already carries, which client-go refuses beside a Transport.
	out.TLSClientConfig = rest.TLSClientConfig{}
	out.BearerToken, out.BearerTokenFile, out.Username, out.Password = "", "", "", ""
	out.Impersonate = rest.ImpersonationConfig{}
	out.AuthProvider, out.ExecProvider = nil, nil
	out.Transport = &wireTransport{in: in, op: op, next: wire}
	out.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
		return &gateTransport{op: op, next: rt}
	}
	return out, nil
}

// gateTransport stops every request of an operator that crashed.
type gateTransport struct {
	op   *operator
	next http.RoundTripper
}

func (t *gateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.op.mu.Lock()
	dead := t.op.dead
	t.op.mu.Unlock()
	if dead {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrCrashed
	}
	return t.next.RoundTrip(req)
}

// operator is the state every client of one operator shares: once it crashed, none of its
// clients reaches the API server.
type operator struct {
	mu   sync.Mutex
	dead bool
}

// wireTransport counts the writes and injects the faults, at the connection.
type wireTransport struct {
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

func (t *wireTransport) RoundTrip(req *http.Request) (*http.Response, error) {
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
