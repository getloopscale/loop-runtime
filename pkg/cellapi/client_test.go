// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

const trustDomain = "cells.test"

// pki is a server CA, a cell CA and the files of one cell's credentials.
type pki struct {
	serverCA, cellCA *cellapitest.CA
	dir              string
	creds            *cellapi.FileCredentials
}

func newPKI(t *testing.T, cellID string) *pki {
	t.Helper()
	p := &pki{serverCA: cellapitest.NewCA(t, "server"), cellCA: cellapitest.NewCA(t, "cells"), dir: t.TempDir()}
	_, certPEM, keyPEM := p.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, cellID))
	p.creds = &cellapi.FileCredentials{
		CertFile:     cellapitest.WriteFile(t, p.dir, "tls.crt", certPEM),
		KeyFile:      cellapitest.WriteFile(t, p.dir, "tls.key", keyPEM),
		ServerCAFile: cellapitest.WriteFile(t, p.dir, "ca.crt", p.serverCA.PEM),
	}
	return p
}

// recorded is one request the gateway double received.
type recorded struct {
	// encodings are the values of the request's SnapshotEncodingsHeader.
	encodings                  []string
	path, contentType, cellURI string
	body                       []byte
}

// gateway is a mutual TLS server that answers each path as scripted and records what
// it received and which cell certificate it came with.
type gateway struct {
	srv      *httptest.Server
	mu       sync.Mutex
	got      []recorded
	answers  map[string]func(http.ResponseWriter)
	serverCA *cellapitest.CA
}

func (p *pki) startGateway(t *testing.T, mutate func(*tls.Config)) *gateway {
	t.Helper()
	g := &gateway{answers: map[string]func(http.ResponseWriter){}, serverCA: p.serverCA}
	g.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec := recorded{path: r.URL.Path, contentType: r.Header.Get("Content-Type"), encodings: r.Header.Values(cellapi.SnapshotEncodingsHeader), body: body}
		if len(r.TLS.PeerCertificates) > 0 && len(r.TLS.PeerCertificates[0].URIs) > 0 {
			rec.cellURI = r.TLS.PeerCertificates[0].URIs[0].String()
		}
		g.mu.Lock()
		g.got = append(g.got, rec)
		answer := g.answers[r.URL.Path]
		g.mu.Unlock()
		if answer == nil {
			http.Error(w, "no answer scripted", http.StatusTeapot)
			return
		}
		answer(w)
	}))
	pair, _, _ := p.serverCA.Issue(t, cellapitest.ServerLeaf())
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(p.cellCA.Cert)
	g.srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs,
	}
	if mutate != nil {
		mutate(g.srv.TLS)
	}
	g.srv.StartTLS()
	t.Cleanup(g.srv.Close)
	return g
}

func (g *gateway) answer(path string, status int, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answers[path] = func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func (g *gateway) requests() []recorded {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]recorded(nil), g.got...)
}

func (p *pki) client(t *testing.T, g *gateway, maxClaim int64) *cellapi.Client {
	t.Helper()
	c, err := cellapi.NewClient(cellapi.ClientConfig{BaseURL: g.srv.URL, Transport: p.creds, Timeout: 10 * time.Second, MaxClaimBytes: maxClaim})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const (
	commandID = "6f0c4a52-3d4e-4b8f-9a51-0d6f2c1e9a10"
	claimID   = "0b6a2f8e-5c1d-4e7a-8f3b-2a9c6d4e1f20"
	ackPath   = "/v1/cell/commands/" + commandID + "/acknowledge"
)

// Each request goes to its route as one JSON object of the contract's fields, with the
// cell's certificate.
func TestClientSendsEachRequestOfTheContract(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	ctx := context.Background()
	g.answer("/v1/cell/commands/claim", http.StatusOK, `{"commands":[{"id":"`+commandID+`","claim_id":"`+claimID+`","kind":"apply","revision":3,"snapshot":"c25hcHNob3Q=","restore_generation":2}]}`)
	g.answer(ackPath, http.StatusOK, `{"outcome":"acknowledged"}`)
	g.answer("/v1/cell/commands/"+commandID+"/defer", http.StatusOK, `{"outcome":"deferred"}`)
	g.answer("/v1/cell/commands/"+commandID+"/fail", http.StatusOK, `{"outcome":"failed"}`)
	g.answer("/v1/cell/commands/"+commandID+"/retired", http.StatusOK, `{"outcome":"acknowledged"}`)
	g.answer("/v1/cell/statuses", http.StatusOK, `{"outcome":"accepted"}`)
	g.answer("/v1/cell/statuses/versions", http.StatusOK, `{"versions":[4,0],"outcomes":[{"outcome":"succeeded","active_revision":3},{"outcome":"none","active_revision":0}]}`)
	g.answer("/v1/cell/observation", http.StatusOK, `{"outcome":"opened"}`)

	cmds, err := c.Claim(ctx, 4)
	if err != nil || len(cmds) != 1 || cmds[0].ID != commandID || cmds[0].Revision != 3 || string(cmds[0].Snapshot) != "snapshot" || cmds[0].RestoreGeneration != 2 {
		t.Fatalf("Claim = %+v, %v", cmds, err)
	}
	steps := []struct {
		name string
		call func() error
		path string
		want string
	}{
		{"acknowledge", func() error {
			return c.Acknowledge(ctx, commandID, cellapi.Acknowledgement{ClaimID: claimID, ResourceUID: "uid-2", Generation: 3, SnapshotDigest: "ab"})
		}, ackPath, `{"claim_id":"` + claimID + `","resource_uid":"uid-2","generation":3,"snapshot_digest":"ab"}`},
		{"defer", func() error {
			return c.Defer(ctx, commandID, cellapi.Deferral{ClaimID: claimID, RetryAfterSeconds: 30, Reason: "busy"})
		}, "/v1/cell/commands/" + commandID + "/defer", `{"claim_id":"` + claimID + `","retry_after_seconds":30,"reason":"busy"}`},
		{"fail", func() error {
			return c.Fail(ctx, commandID, cellapi.Failure{ClaimID: claimID, Reason: "bad"})
		}, "/v1/cell/commands/" + commandID + "/fail", `{"claim_id":"` + claimID + `","reason":"bad"}`},
		{"retired", func() error {
			return c.Retired(ctx, commandID, cellapi.Retirement{ClaimID: claimID})
		}, "/v1/cell/commands/" + commandID + "/retired", `{"claim_id":"` + claimID + `"}`},
		{"status", func() error {
			changed, err := c.ReportStatus(ctx, cellapi.Status{EnvironmentUID: "e", SessionID: "s", ReportSeq: 5, Version: 7, ResourceUID: "u", PlacementEpoch: 1, Revision: 3, Generation: 2, ObservedGeneration: 2, Ready: true, SnapshotDigest: "ab",
				Components: []cellapi.Component{{Name: "web", Role: "server-direct", Epoch: 1, Revision: 3, Generation: 2, State: "Ready", Reason: "Available"}}})
			if err == nil && !changed {
				return errors.New("an accepted status is reported unchanged")
			}
			return err
		}, "/v1/cell/statuses", `{"environment_uid":"e","session_id":"s","report_seq":5,"version":7,"resource_uid":"u","placement_epoch":1,"revision":3,"generation":2,"observed_generation":2,"ready":true,"snapshot_digest":"ab","components":[{"name":"web","role":"server-direct","epoch":1,"revision":3,"generation":2,"state":"Ready","reason":"Available"}]}`},
		{"unavailable", func() error {
			_, err := c.ReportStatus(ctx, cellapi.Status{EnvironmentUID: "e", SessionID: "s", ReportSeq: 5, UnavailableReason: cellapi.UnavailableReadFailed})
			return err
		}, "/v1/cell/statuses", `{"environment_uid":"e","session_id":"s","report_seq":5,"unavailable_reason":"READ_FAILED","version":0,"resource_uid":"","placement_epoch":0,"revision":0,"generation":0,"observed_generation":0,"ready":false,"snapshot_digest":"","components":null}`},
		{"observe", func() error {
			outcome, err := c.Observe(ctx, cellapi.Observation{SessionID: "s", ReportSeq: 5})
			if err == nil && outcome != cellapi.OutcomeOpened {
				return fmt.Errorf("outcome %q, want opened", outcome)
			}
			return err
		}, "/v1/cell/observation", `{"session_id":"s","report_seq":5}`},
		{"versions", func() error {
			versions, outcomes, err := c.StatusVersions(ctx, []string{"e", "f"}, []cellapi.CandidateRef{{PlacementEpoch: 1, Revision: 3}, {}})
			if err == nil && (len(versions) != 2 || versions[0] != 4 || versions[1] != 0) {
				return fmt.Errorf("versions %v, want [4 0]", versions)
			}
			want := []cellapi.CandidateOutcome{{Outcome: cellapi.CandidateSucceeded, ActiveRevision: 3}, {Outcome: cellapi.CandidateNone}}
			if err == nil && !slices.Equal(outcomes, want) {
				return fmt.Errorf("outcomes %+v, want %+v", outcomes, want)
			}
			return err
		}, "/v1/cell/statuses/versions", `{"environment_uids":["e","f"],"candidates":[{"placement_epoch":1,"revision":3},{"placement_epoch":0,"revision":0}]}`},
		// A request with no environment names its candidates as an empty list, not null:
		// the gateway refuses a request without them.
		{"no versions", func() error {
			g.answer("/v1/cell/statuses/versions", http.StatusOK, `{"versions":[],"outcomes":[]}`)
			_, _, err := c.StatusVersions(ctx, nil, nil)
			return err
		}, "/v1/cell/statuses/versions", `{"environment_uids":[],"candidates":[]}`},
	}
	for _, s := range steps {
		if err := s.call(); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
	}
	got := g.requests()
	if len(got) != 1+len(steps) {
		t.Fatalf("the gateway received %d requests, want %d", len(got), 1+len(steps))
	}
	if string(got[0].body) != `{"batch":4,"protocol_version":2}` {
		t.Fatalf("claim body %s, want {\"batch\":4,\"protocol_version\":2}", got[0].body)
	}
	for i, s := range steps {
		r := got[i+1]
		if r.path != s.path || string(r.body) != s.want {
			t.Fatalf("%s: sent %s %s, want %s %s", s.name, r.path, r.body, s.path, s.want)
		}
	}
	for _, r := range got {
		if r.contentType != "application/json" || r.cellURI != "spiffe://"+trustDomain+"/cell/cell-0" {
			t.Fatalf("request %s with content type %q as %q, want application/json as cell-0", r.path, r.contentType, r.cellURI)
		}
	}
}

// What the agent acts on: a refusal with its code, and any answer whose outcome the
// client cannot know as ErrUnavailable, never as a refusal.
func TestClientTellsARefusalFromAnUnknownOutcome(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	ack := func() error {
		return c.Acknowledge(context.Background(), commandID, cellapi.Acknowledgement{ClaimID: claimID, ResourceUID: "u", Generation: 1, SnapshotDigest: "ab"})
	}
	cases := []struct {
		name   string
		status int
		body   string
		code   string // "" means ErrUnavailable
	}{
		{"refusal", http.StatusConflict, `{"code":"claim_not_current","error":"expired"}`, cellapi.CodeClaimNotCurrent},
		{"malformed", http.StatusBadRequest, `{"code":"invalid_request","error":"bad"}`, cellapi.CodeInvalidRequest},
		{"unavailable", http.StatusServiceUnavailable, `{"code":"unavailable","error":"the outbox is unavailable"}`, ""},
		{"a proxy's page", http.StatusBadGateway, `<html>bad gateway</html>`, ""},
		{"a refusal without a code", http.StatusConflict, `{"error":"no code"}`, ""},
		{"another outcome", http.StatusOK, `{"outcome":"deferred"}`, ""},
		{"an answer cut short", http.StatusOK, `{"outcome":"ackn`, ""},
		{"two answers", http.StatusOK, `{"outcome":"acknowledged"}{"outcome":"acknowledged"}`, ""},
	}
	for _, tc := range cases {
		g.answer(ackPath, tc.status, tc.body)
		err := ack()
		if tc.code != "" {
			var refusal *cellapi.RefusalError
			if !errors.As(err, &refusal) || refusal.Code != tc.code || refusal.StatusCode != tc.status || errors.Is(err, cellapi.ErrUnavailable) {
				t.Fatalf("%s: %v, want a refusal %d %s", tc.name, err, tc.status, tc.code)
			}
			continue
		}
		if !errors.Is(err, cellapi.ErrUnavailable) || cellapi.CodeOf(err) != "" {
			t.Fatalf("%s: %v, want ErrUnavailable and no code", tc.name, err)
		}
	}
}

// A status the outbox held is unchanged, not an error; versions must answer one number per
// environment asked, and no more environments than MaxVersionsBatch are asked.
func TestClientReadsStatusOutcomesAndVersions(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	ctx := context.Background()
	g.answer("/v1/cell/statuses", http.StatusOK, `{"outcome":"unchanged"}`)
	if changed, err := c.ReportStatus(ctx, cellapi.Status{EnvironmentUID: "e"}); err != nil || changed {
		t.Fatalf("unchanged: %v, %v, want false and no error", changed, err)
	}
	two := []cellapi.CandidateRef{{PlacementEpoch: 1, Revision: 2}, {PlacementEpoch: 1, Revision: 5}}
	for _, tc := range []struct{ name, answer string }{
		{"one version for two environments", `{"versions":[1],"outcomes":[{"outcome":"none"},{"outcome":"none"}]}`},
		{"no outcome", `{"versions":[1,2]}`},
		{"one outcome for two environments", `{"versions":[1,2],"outcomes":[{"outcome":"in_flight"}]}`},
		{"an outcome the contract does not name", `{"versions":[1,2],"outcomes":[{"outcome":"in_flight"},{"outcome":"activated"}]}`},
	} {
		g.answer("/v1/cell/statuses/versions", http.StatusOK, tc.answer)
		if _, _, err := c.StatusVersions(ctx, []string{"e", "f"}, two); !errors.Is(err, cellapi.ErrUnavailable) {
			t.Fatalf("%s: %v, want ErrUnavailable", tc.name, err)
		}
	}
	before := len(g.requests())
	if _, _, err := c.StatusVersions(ctx, make([]string, cellapi.MaxVersionsBatch+1), make([]cellapi.CandidateRef, cellapi.MaxVersionsBatch+1)); err == nil || errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("%d environments: %v, want a refusal before any request", cellapi.MaxVersionsBatch+1, err)
	}
	if _, _, err := c.StatusVersions(ctx, []string{"e", "f"}, two[:1]); err == nil || errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("one candidate for two environments: %v, want a refusal before any request", err)
	}
	if len(g.requests()) != before {
		t.Fatal("a versions request the client must refuse was sent")
	}
}

// The largest versions request the reporter sends fits the bound the gateway reads it
// with: MaxVersionsBatch environment UIDs, each with a candidate at the largest epoch and
// revision.
func TestMaxVersionsRequestHoldsTheLargestBatch(t *testing.T) {
	req := cellapi.StatusVersionsRequest{}
	for range cellapi.MaxVersionsBatch {
		req.EnvironmentUIDs = append(req.EnvironmentUIDs, "ffffffff-ffff-ffff-ffff-ffffffffffff")
		req.Candidates = append(req.Candidates, cellapi.CandidateRef{PlacementEpoch: math.MaxInt64, Revision: math.MaxInt64})
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := cellapi.MaxRequestBytesOf("/v1/cell/statuses/versions"); len(body) > got {
		t.Fatalf("the largest versions request has %d bytes, the gateway reads at most %d", len(body), got)
	}
}

// A redirect is not followed: the reply would go elsewhere.
func TestClientDoesNotFollowARedirect(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	g.mu.Lock()
	g.answers[ackPath] = func(w http.ResponseWriter) {
		w.Header().Set("Location", "/v1/cell/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	g.mu.Unlock()
	err := c.Acknowledge(context.Background(), commandID, cellapi.Acknowledgement{ClaimID: claimID})
	if !errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("Acknowledge = %v, want ErrUnavailable", err)
	}
	for _, r := range g.requests() {
		if r.path == "/v1/cell/elsewhere" {
			t.Fatal("the client followed the redirect")
		}
	}
}

// The answer to a claim is read up to MaxClaimBytes; a longer one is an unknown outcome.
func TestClientBoundsTheAnswerToAClaim(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	const limit = 8 << 10
	c := p.client(t, g, limit)
	answer := func(snapshotBytes int) string {
		raw, err := json.Marshal(cellapi.ClaimResponse{Commands: []cellapi.Command{{ID: commandID, Snapshot: bytes.Repeat([]byte("x"), snapshotBytes)}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	fits := answer(4 << 10)
	if len(fits) > limit {
		t.Fatalf("the fitting answer has %d bytes", len(fits))
	}
	g.answer("/v1/cell/commands/claim", http.StatusOK, fits)
	if cmds, err := c.Claim(context.Background(), 1); err != nil || len(cmds) != 1 {
		t.Fatalf("Claim of %d bytes = %d commands, %v", len(fits), len(cmds), err)
	}
	g.answer("/v1/cell/commands/claim", http.StatusOK, answer(limit))
	if _, err := c.Claim(context.Background(), 1); !errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("Claim above the limit = %v, want ErrUnavailable", err)
	}
}

// A request above the gateway's limit is not sent.
func TestClientDoesNotSendARequestAboveTheLimit(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	err := c.Fail(context.Background(), commandID, cellapi.Failure{ClaimID: claimID, Reason: strings.Repeat("r", cellapi.MaxRequestBytes)})
	if err == nil || errors.Is(err, cellapi.ErrUnavailable) || cellapi.CodeOf(err) != "" {
		t.Fatalf("Fail with a long reason = %v, want a local error", err)
	}
	if n := len(g.requests()); n != 0 {
		t.Fatalf("the gateway received %d requests, want none", n)
	}
}

func TestNewClientRefusesAConfigurationItCannotUse(t *testing.T) {
	p := newPKI(t, "cell-0")
	ok := cellapi.ClientConfig{BaseURL: "https://gateway.test:8443", Transport: p.creds, Timeout: time.Second, MaxClaimBytes: 1 << 20}
	if _, err := cellapi.NewClient(ok); err != nil {
		t.Fatalf("NewClient(%+v) = %v", ok, err)
	}
	for name, mutate := range map[string]func(*cellapi.ClientConfig){
		"plain http":                   func(c *cellapi.ClientConfig) { c.BaseURL = "http://gateway.test" },
		"no host":                      func(c *cellapi.ClientConfig) { c.BaseURL = "https://" },
		"a path":                       func(c *cellapi.ClientConfig) { c.BaseURL = "https://gateway.test/prefix" },
		"a query":                      func(c *cellapi.ClientConfig) { c.BaseURL = "https://gateway.test?x=1" },
		"a user":                       func(c *cellapi.ClientConfig) { c.BaseURL = "https://u@gateway.test" },
		"no transport":                 func(c *cellapi.ClientConfig) { c.Transport = nil },
		"no timeout":                   func(c *cellapi.ClientConfig) { c.Timeout = 0 },
		"a small claim":                func(c *cellapi.ClientConfig) { c.MaxClaimBytes = 1 },
		"not a URL at all":             func(c *cellapi.ClientConfig) { c.BaseURL = "https://gateway.test:port" },
		"an encoding it does not know": func(c *cellapi.ClientConfig) { c.SnapshotEncodings = []string{"br"} },
		"the identity as an encoding":  func(c *cellapi.ClientConfig) { c.SnapshotEncodings = []string{cellapi.SnapshotEncodingIdentity} },
	} {
		cfg := ok
		mutate(&cfg)
		if _, err := cellapi.NewClient(cfg); err == nil {
			t.Errorf("%s: NewClient succeeded", name)
		}
	}
}

// An outcome the client does not know carries no code, not even one of an earlier
// refusal that a shared context was cancelled with: the agent would act on a refusal this
// request never got.
func TestClientUnknownOutcomeCarriesNoCode(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	g.answer(ackPath, http.StatusConflict, `{"code":"claim_not_current","error":"expired"}`)
	earlier := c.Acknowledge(context.Background(), commandID, cellapi.Acknowledgement{ClaimID: claimID})
	if cellapi.CodeOf(earlier) != cellapi.CodeClaimNotCurrent {
		t.Fatalf("first reply: %v, want claim_not_current", earlier)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(earlier)
	err := c.Acknowledge(ctx, commandID, cellapi.Acknowledgement{ClaimID: claimID})
	if !errors.Is(err, cellapi.ErrUnavailable) || cellapi.CodeOf(err) != "" {
		t.Fatalf("reply under a context cancelled by a refusal: %v, code %q, want ErrUnavailable and no code", err, cellapi.CodeOf(err))
	}
	var refusal *cellapi.RefusalError
	if errors.As(err, &refusal) {
		t.Fatalf("reply under a context cancelled by a refusal carries the refusal %v", refusal)
	}
}

// The bound is exact: an answer of one byte above MaxClaimBytes is refused even when it
// is a whole JSON value.
func TestClientBoundsTheAnswerToAClaimToTheByte(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	const limit = 8 << 10
	c := p.client(t, g, limit)
	answer := func(total int) string {
		head, tail := `{"commands":[],"pad":"`, `"}`
		return head + strings.Repeat("x", total-len(head)-len(tail)) + tail
	}
	g.answer("/v1/cell/commands/claim", http.StatusOK, answer(limit))
	if _, err := c.Claim(context.Background(), 1); err != nil {
		t.Fatalf("Claim of exactly %d bytes = %v", limit, err)
	}
	g.answer("/v1/cell/commands/claim", http.StatusOK, answer(limit+1))
	if _, err := c.Claim(context.Background(), 1); !errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("Claim of %d bytes = %v, want ErrUnavailable", limit+1, err)
	}
}

// The same while the answer is being read: the gateway sent the status and part of the
// body when the context is cancelled with an earlier refusal as its cause.
func TestClientUnknownOutcomeInFlightCarriesNoCode(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	earlier := &cellapi.RefusalError{StatusCode: http.StatusConflict, Code: cellapi.CodeClaimNotCurrent, Message: "expired"}
	sent, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) }) // runs before the server's Close
	g.mu.Lock()
	g.answers[ackPath] = func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"outcome":`)
		w.(http.Flusher).Flush()
		close(sent)
		<-release // the rest of the answer never comes before the test ends
	}
	g.mu.Unlock()
	ctx, cancel := context.WithCancelCause(context.Background())
	go func() {
		<-sent
		cancel(earlier)
	}()
	err := c.Acknowledge(ctx, commandID, cellapi.Acknowledgement{ClaimID: claimID})
	var refusal *cellapi.RefusalError
	if !errors.Is(err, cellapi.ErrUnavailable) || cellapi.CodeOf(err) != "" || errors.As(err, &refusal) {
		t.Fatalf("reply cancelled while its answer was read: %v, code %q, want ErrUnavailable and no code", err, cellapi.CodeOf(err))
	}
}

// MaxStatusRequestBytes holds a status of MaxComponents components with every field at
// the most the release's status holds, and the client sends it; a larger status is
// refused before any request.
func TestMaxStatusBytesHoldTheLargestStatus(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	c := p.client(t, g, 1<<20)
	g.answer("/v1/cell/statuses", http.StatusOK, `{"outcome":"accepted"}`)
	largest := cellapi.Status{
		EnvironmentUID: "6f0c4a52-3d4e-4b8f-9a51-0d6f2c1e9a10", SessionID: "5d2e8f1a-3b4c-4d6e-9f0a-1b2c3d4e5f60",
		ReportSeq: math.MaxInt64, Version: math.MaxInt64, ResourceUID: strings.Repeat("u", 128),
		PlacementEpoch: math.MaxInt64, Revision: math.MaxInt64, Generation: math.MaxInt64, ObservedGeneration: math.MaxInt64,
		Ready: true, SnapshotDigest: strings.Repeat("a", 64),
	}
	for i := range cellapi.MaxComponents {
		largest.Components = append(largest.Components, cellapi.Component{
			Name: fmt.Sprintf("%063d", i), Role: strings.Repeat("r", 63), Epoch: math.MaxInt64, Revision: math.MaxInt64,
			Generation: math.MaxInt64, State: "Progressing", Reason: strings.Repeat("R", 128),
		})
	}
	if _, err := c.ReportStatus(context.Background(), largest); err != nil {
		t.Fatalf("the largest status: %v", err)
	}
	before := len(g.requests())
	larger := largest
	larger.ResourceUID = strings.Repeat("u", cellapi.MaxStatusRequestBytes)
	if _, err := c.ReportStatus(context.Background(), larger); err == nil || errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("a status above %d bytes: %v, want a refusal before any request", cellapi.MaxStatusRequestBytes, err)
	}
	if len(g.requests()) != before {
		t.Fatal("an oversized status was sent")
	}
}

// A claim names the encodings the client reads besides the identity in its header, and a
// client that reads none sends no header, as one of an earlier release.
func TestClientNamesTheSnapshotEncodingsItReads(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	g.answer("/v1/cell/commands/claim", http.StatusOK, `{"commands":[]}`)
	plain := p.client(t, g, 1<<20)
	gz, err := cellapi.NewClient(cellapi.ClientConfig{BaseURL: g.srv.URL, Transport: p.creds, Timeout: 10 * time.Second,
		MaxClaimBytes: 1 << 20, SnapshotEncodings: []string{cellapi.SnapshotEncodingGzip}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*cellapi.Client{plain, gz} {
		if _, err := c.Claim(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
	}
	got := g.requests()
	if len(got) != 2 || len(got[0].encodings) != 0 || len(got[1].encodings) != 1 || got[1].encodings[0] != cellapi.SnapshotEncodingGzip {
		t.Fatalf("claims sent encodings %v and %v, want none and gzip", got[0].encodings, got[1].encodings)
	}
}
