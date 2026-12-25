// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

const trustDomain = "cells.test"

type registry map[string]string

func (r registry) CellStatus(_ context.Context, cellID string) (string, error) {
	if s, ok := r[cellID]; ok {
		if s == "unavailable" {
			return "", errors.New("connection refused")
		}
		return s, nil
	}
	return "", cellgateway.ErrCellNotServed
}

type recordingOutbox struct {
	mu    sync.Mutex
	cells []string
	// calls are the replies the outbox was asked to act on, in order.
	calls []any
	// refuse is what every reply gets back.
	refuse error
	// unchanged makes every status one the outbox already held.
	unchanged bool
	// snapshots, when set, are the canonical snapshots of the commands a claim hands out,
	// one command each.
	snapshots [][]byte
	// generations, when set, are the restore generations of the commands a claim hands out,
	// one command each.
	generations []int64
}

func (o *recordingOutbox) record(call any) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, call)
	return o.refuse
}

func (o *recordingOutbox) Acknowledge(_ context.Context, ack ports.DeliveryAck) error {
	return o.record(ack)
}

type deferCall struct {
	claim      ports.DeliveryClaim
	retryAfter time.Duration
	reason     string
}

func (o *recordingOutbox) Defer(_ context.Context, claim ports.DeliveryClaim, retryAfter time.Duration, reason string) error {
	return o.record(deferCall{claim, retryAfter, reason})
}

type failCall struct {
	claim  ports.DeliveryClaim
	reason string
}

func (o *recordingOutbox) Fail(_ context.Context, claim ports.DeliveryClaim, reason string) error {
	return o.record(failCall{claim, reason})
}

func (o *recordingOutbox) ReportStatus(_ context.Context, st ports.DeliveryStatus) (bool, error) {
	err := o.record(st)
	o.mu.Lock()
	defer o.mu.Unlock()
	return err == nil && !o.unchanged, err
}

type versionsCall struct {
	cellID string
	uids   []string
}

// StatusVersions answers version i+1 for the i-th environment.
func (o *recordingOutbox) ObserveCell(_ context.Context, r ports.CellReport) (ports.CellReportOutcome, error) {
	if err := o.record(r); err != nil {
		return "", err
	}
	return ports.CellReportTaken, nil
}

func (o *recordingOutbox) StatusVersions(_ context.Context, cellID string, uids []string) ([]int64, error) {
	if err := o.record(versionsCall{cellID, uids}); err != nil {
		return nil, err
	}
	out := make([]int64, len(uids))
	for i := range out {
		out[i] = int64(i + 1)
	}
	return out, nil
}

type outcomesCall struct {
	cellID     string
	candidates []ports.DeliveryCandidate
}

// CandidateOutcomes answers in_flight for a candidate of revision 1, succeeded with that
// revision ACTIVE for every other named revision, and none for revision 0.
func (o *recordingOutbox) CandidateOutcomes(_ context.Context, cellID string, candidates []ports.DeliveryCandidate) ([]ports.DeliveryCandidateOutcome, error) {
	if err := o.record(outcomesCall{cellID, candidates}); err != nil {
		return nil, err
	}
	out := make([]ports.DeliveryCandidateOutcome, len(candidates))
	for i, c := range candidates {
		switch c.Revision {
		case 0:
			out[i] = ports.DeliveryCandidateOutcome{Outcome: ports.DeliveryCandidateNone}
		case 1:
			out[i] = ports.DeliveryCandidateOutcome{Outcome: ports.DeliveryCandidateInFlight}
		default:
			out[i] = ports.DeliveryCandidateOutcome{Outcome: ports.DeliveryCandidateSucceeded, ActiveRevision: c.Revision}
		}
	}
	return out, nil
}

func (o *recordingOutbox) recorded() []any {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]any(nil), o.calls...)
}

func (o *recordingOutbox) refuseWith(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.refuse = err
}

func (o *recordingOutbox) Claim(_ context.Context, cellID string, lease time.Duration, batch int32) ([]ports.ClaimedDeliveryCommand, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cells = append(o.cells, cellID)
	if o.snapshots != nil {
		var out []ports.ClaimedDeliveryCommand
		for i, s := range o.snapshots {
			out = append(out, ports.ClaimedDeliveryCommand{DeliveryCommand: ports.DeliveryCommand{
				ID: fmt.Sprintf("c-%d", i), CellID: cellID, SnapshotDigest: hexSHA256(s),
			}, ClaimID: fmt.Sprintf("claim-%d", i), Snapshot: s})
		}
		return out, nil
	}
	if o.generations != nil {
		var out []ports.ClaimedDeliveryCommand
		for i, g := range o.generations {
			out = append(out, ports.ClaimedDeliveryCommand{DeliveryCommand: ports.DeliveryCommand{
				ID: fmt.Sprintf("c-%d", i), CellID: cellID,
			}, ClaimID: fmt.Sprintf("claim-%d", i), RestoreGeneration: g})
		}
		return out, nil
	}
	return []ports.ClaimedDeliveryCommand{{DeliveryCommand: ports.DeliveryCommand{ID: "c-" + cellID, CellID: cellID}, ClaimID: "claim", RestoreGeneration: 3}}, nil
}

func (o *recordingOutbox) claimed() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.cells...)
}

// gateway is a running cell gateway with its CA and files.
type gateway struct {
	url      string
	serverCA *cellapitest.CA
	cellCA   *cellapitest.CA
	dir      string
	outbox   *recordingOutbox
	clock    *clock
	logs     *syncBuffer
}

// syncBuffer is the gateway's log in a test, written by the server's goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// clock is the gateway's clock in a test: fixed at its start, moved only by advance.
type clock struct {
	start  time.Time
	offset atomic.Int64
}

func (c *clock) Now() time.Time { return c.start.Add(time.Duration(c.offset.Load())) }

func (c *clock) advance(d time.Duration) { c.offset.Add(int64(d)) }

// testMaxConnectionAge is the gateway's maximum connection age in these tests.
const testMaxConnectionAge = 10 * time.Minute

func startGateway(t *testing.T, reg registry) *gateway {
	t.Helper()
	g := &gateway{serverCA: cellapitest.NewCA(t, "server"), cellCA: cellapitest.NewCA(t, "cells"), dir: t.TempDir(), outbox: &recordingOutbox{}, clock: &clock{start: time.Now()}, logs: &syncBuffer{}}
	_, certPEM, keyPEM := g.serverCA.Issue(t, cellapitest.ServerLeaf())
	creds := &cellgateway.FileCredentials{
		CertFile:     cellapitest.WriteFile(t, g.dir, "tls.crt", certPEM),
		KeyFile:      cellapitest.WriteFile(t, g.dir, "tls.key", keyPEM),
		ClientCAFile: cellapitest.WriteFile(t, g.dir, "ca.crt", g.cellCA.PEM),
	}
	if err := creds.Load(); err != nil {
		t.Fatal(err)
	}
	server, err := cellgateway.NewServer(cellgateway.Config{
		TrustDomain: trustDomain, ClientCAs: creds.ClientCAs, MaxConnectionAge: testMaxConnectionAge, Now: g.clock.Now,
		Registry: reg, Outbox: g.outbox, Lease: time.Minute, MaxBatch: 8,
		Logger: slog.New(slog.NewJSONHandler(g.logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(server.Handler)
	srv.Config = server
	srv.TLS = creds.TLSConfig()
	srv.StartTLS()
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

// client presents cert (none when nil) and trusts the gateway's CA only.
func (g *gateway) client(cert *tls.Certificate) *http.Client {
	roots := x509.NewCertPool()
	roots.AddCert(g.serverCA.Cert)
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 10 * time.Second}
}

func (g *gateway) claim(t *testing.T, c *http.Client, body string) (int, []byte, error) {
	t.Helper()
	return g.post(t, c, "/v1/cell/commands/claim", body)
}

func (g *gateway) post(t *testing.T, c *http.Client, path, body string) (int, []byte, error) {
	t.Helper()
	return g.postWith(t, c, path, body, nil)
}

func (g *gateway) postWith(t *testing.T, c *http.Client, path, body string, header http.Header) (int, []byte, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, g.url+path, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	return resp.StatusCode, out, err
}

// A connection without a certificate the cell CA issued for client authentication, and
// still valid, never reaches a route.
func TestGatewayRefusesAConnectionWithoutAValidCellCertificate(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	other := cellapitest.NewCA(t, "other")
	fromOther, _, _ := other.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	serverUsage := cellapitest.CellLeaf(trustDomain, "cell-0")
	serverUsage.Usage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	withServerUsage, _, _ := g.cellCA.Issue(t, serverUsage)
	expiredLeaf := cellapitest.CellLeaf(trustDomain, "cell-0")
	expiredLeaf.NotBefore, expiredLeaf.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
	expired, _, _ := g.cellCA.Issue(t, expiredLeaf)
	futureLeaf := cellapitest.CellLeaf(trustDomain, "cell-0")
	futureLeaf.NotBefore, futureLeaf.NotAfter = time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)
	future, _, _ := g.cellCA.Issue(t, futureLeaf)
	for name, cert := range map[string]*tls.Certificate{
		"no certificate": nil, "another CA": &fromOther, "server usage only": &withServerUsage,
		"expired": &expired, "not yet valid": &future,
	} {
		if status, _, err := g.claim(t, g.client(cert), `{"batch":1,"protocol_version":2}`); err == nil {
			t.Errorf("%s: status %d, want the handshake refused", name, status)
		}
	}
	valid, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	tls12 := g.client(&valid)
	tls12.Transport.(*http.Transport).TLSClientConfig.MinVersion = tls.VersionTLS12
	tls12.Transport.(*http.Transport).TLSClientConfig.MaxVersion = tls.VersionTLS12
	if status, _, err := g.claim(t, tls12, `{"batch":1,"protocol_version":2}`); err == nil {
		t.Errorf("TLS 1.2: status %d, want the handshake refused", status)
	}
	if got := g.outbox.claimed(); len(got) != 0 {
		t.Fatalf("the outbox was asked for %v", got)
	}
}

// The cell comes from the certificate: a certificate that names no cell is refused, and a
// body that names one is not a claim request.
func TestGatewayServesACellOnlyAsItsCertificateNamesIt(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active", "cell-1": "active"})
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	status, raw, err := g.claim(t, g.client(&cell0), `{"batch":2,"protocol_version":2}`)
	if err != nil || status != http.StatusOK {
		t.Fatalf("claim as cell-0: %d %s, %v", status, raw, err)
	}
	var body struct {
		Commands []struct {
			ID string `json:"id"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Commands) != 1 || body.Commands[0].ID != "c-cell-0" {
		t.Fatalf("claim response = %+v, %v, want cell-0's command", body, err)
	}
	if status, _, err := g.claim(t, g.client(&cell0), `{"batch":1,"protocol_version":2,"cell_id":"cell-1"}`); err != nil || status != http.StatusBadRequest {
		t.Fatalf("claim naming cell-1 in the body: %d, %v, want 400", status, err)
	}
	for name, leaf := range map[string]cellapitest.Leaf{
		"another trust domain": cellapitest.CellLeaf("other.test", "cell-1"),
		"no URI SAN":           {Usage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}},
	} {
		cert, _, _ := g.cellCA.Issue(t, leaf)
		if status, _, err := g.claim(t, g.client(&cert), `{"batch":1,"protocol_version":2}`); err != nil || status != http.StatusUnauthorized {
			t.Errorf("%s: %d, %v, want 401", name, status, err)
		}
	}
	if got := g.outbox.claimed(); len(got) != 1 || got[0] != "cell-0" {
		t.Fatalf("the outbox was asked for %v, want cell-0 once", got)
	}
}

// Each request checks the registry: an unregistered or retired cell is refused, a draining
// one is served, and a registry that cannot answer refuses rather than admits.
func TestGatewayAdmitsOnlyARegisteredCellThatIsNotRetired(t *testing.T) {
	reg := registry{"cell-active": "active", "cell-draining": "draining", "cell-retired": "retired", "cell-down": "unavailable"}
	g := startGateway(t, reg)
	for cellID, want := range map[string]int{
		"cell-active": http.StatusOK, "cell-draining": http.StatusOK, "cell-retired": http.StatusForbidden,
		"cell-unknown": http.StatusForbidden, "cell-down": http.StatusServiceUnavailable,
	} {
		cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, cellID))
		if status, _, err := g.claim(t, g.client(&cert), `{"batch":1,"protocol_version":2}`); err != nil || status != want {
			t.Errorf("%s: %d, %v, want %d", cellID, status, err, want)
		}
	}
}

// A claim asks for 1 to MaxBatch commands, in a body of one known field.
func TestGatewayRefusesAMalformedClaimRequest(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	for _, body := range []string{``, `{}`, `{"batch":0,"protocol_version":2}`, `{"batch":9,"protocol_version":2}`, `{"batch":-1}`, `not json`, `{"batch":1}{"batch":1}x`, `{"batch":1}x`, `{"batch":1}{}`, `{"batch":"1"}`} {
		if status, _, err := g.claim(t, g.client(&cell0), body); err != nil || status != http.StatusBadRequest {
			t.Errorf("body %q: %d, %v, want 400", body, status, err)
		}
	}
	resp, err := g.client(&cell0).Get(g.url + "/v1/cell/commands/claim")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d, want 405", resp.StatusCode)
	}
	if got := g.outbox.claimed(); len(got) != 0 {
		t.Fatalf("the outbox was asked for %v", got)
	}
}

// A cell that names gzip in the claim's header gets every snapshot in gzip, and the digest of
// the canonical bytes. A cell that names nothing gets the canonical bytes, as a gateway of an
// earlier release sent them, while they fit in what travels; a larger one is failed with the
// reason, since that cell cannot take it, and the claim hands out the others.
func TestGatewaySendsGzipOnlyToACellThatReadsIt(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	small := []byte(`{"schemaVersion":1,"roots":[],"objects":[]}`)
	large := bytes.Repeat([]byte("a"), cellapi.MaxSnapshotBytes+1)
	g.outbox.snapshots = [][]byte{small, large}
	cell0, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	claim := func(header http.Header) cellapi.ClaimResponse {
		t.Helper()
		status, raw, err := g.postWith(t, g.client(&cell0), "/v1/cell/commands/claim", `{"batch":2,"protocol_version":2}`, header)
		if err != nil || status != http.StatusOK {
			t.Fatalf("claim: %d %s, %v", status, raw, err)
		}
		var out cellapi.ClaimResponse
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	got := claim(http.Header{cellapi.SnapshotEncodingsHeader: {"gzip"}})
	if len(got.Commands) != 2 {
		t.Fatalf("a cell that reads gzip got %d commands, want 2", len(got.Commands))
	}
	for i, c := range got.Commands {
		canonical := g.outbox.snapshots[i]
		if c.SnapshotEncoding != cellapi.SnapshotEncodingGzip {
			t.Fatalf("command %s in encoding %q, want gzip", c.ID, c.SnapshotEncoding)
		}
		decoded, err := cellapi.DecodeSnapshot(c.SnapshotEncoding, c.Snapshot)
		if err != nil || !bytes.Equal(decoded, canonical) || c.SnapshotDigest != hexSHA256(canonical) {
			t.Fatalf("command %s decodes to %d bytes (%v) with digest %s, want the canonical %d bytes and their digest", c.ID, len(decoded), err, c.SnapshotDigest, len(canonical))
		}
	}
	if calls := g.outbox.recorded(); len(calls) != 0 {
		t.Fatalf("a claim of a cell that reads gzip acted on %v", calls)
	}

	got = claim(nil)
	if len(got.Commands) != 1 || got.Commands[0].ID != "c-0" || got.Commands[0].SnapshotEncoding != cellapi.SnapshotEncodingIdentity ||
		!bytes.Equal(got.Commands[0].Snapshot, small) {
		t.Fatalf("a cell that names no encoding got %+v, want only the small snapshot as it is", got.Commands)
	}
	calls := g.outbox.recorded()
	fail, ok := calls[len(calls)-1].(failCall)
	if len(calls) != 1 || !ok || fail.claim != (ports.DeliveryClaim{CellID: "cell-0", CommandID: "c-1", ClaimID: "claim-1"}) ||
		!strings.Contains(fail.reason, cellapi.SnapshotEncodingsHeader) {
		t.Fatalf("the outbox was asked %+v, want the large command failed with a reason that names the header", calls)
	}
}

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// The gateway hands commands only to an agent of cellapi.MinAgentProtocol or later (#1309),
// but for one built before the restore generation, which sends no protocol version and is
// served only while no restore is on record (the next test). Protocol 1 never existed and is
// refused, as is the agent of no version once a restore is on record (servesLegacy): it would
// write a release without the generation. Each refusal names the upgrade and counts against
// the cell, so the cell whose deliveries stopped shows on its own.
func TestGatewayRefusesAClaimFromAnAgentOfAnOlderProtocol(t *testing.T) {
	g := startGateway(t, registry{"cell-old-agent": "active", "cell-new-agent": "active"})
	old, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-old-agent"))
	refusals := metrics.CellAgentProtocolRefusals.WithLabelValues("cell-old-agent")
	before := testutil.ToFloat64(refusals)
	for _, body := range []string{`{"batch":1,"protocol_version":1}`, `{"batch":1}`} {
		status, raw, err := g.claim(t, g.client(&old), body)
		if err != nil || status != http.StatusBadRequest {
			t.Fatalf("claim %s: %d %s, %v, want 400", body, status, raw, err)
		}
		var answer struct {
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(raw, &answer); err != nil || answer.Code != "invalid_request" ||
			!strings.Contains(answer.Error, "upgrade the cell's delivery agent") {
			t.Fatalf("claim %s answered %s, want invalid_request naming the upgrade", body, raw)
		}
	}
	if got := testutil.ToFloat64(refusals) - before; got != 2 {
		t.Fatalf("refusals counted for cell-old-agent: %v, want 2", got)
	}
	// Protocol 1 is refused before the outbox is asked; the agent of no version claims, and
	// its command, at restore generation 3, is given back at once.
	if got := g.outbox.claimed(); len(got) != 1 {
		t.Fatalf("the outbox was asked for %v, want one claim, the agent of no version's", got)
	}
	want := []any{deferCall{ports.DeliveryClaim{CellID: "cell-old-agent", CommandID: "c-cell-old-agent", ClaimID: "claim"}, 0,
		"the cell's agent sends no protocol version and a restore is on record"}}
	if got := g.outbox.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("replies %+v, want the claimed command given back with no delay %+v", got, want)
	}

	current, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-new-agent"))
	status, raw, err := g.claim(t, g.client(&current), `{"batch":1,"protocol_version":2}`)
	if err != nil || status != http.StatusOK {
		t.Fatalf("claim at protocol 2: %d %s, %v", status, raw, err)
	}
	var body struct {
		Commands []struct {
			RestoreGeneration int64 `json:"restore_generation"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Commands) != 1 || body.Commands[0].RestoreGeneration != 3 {
		t.Fatalf("claim response %s, want the command with the outbox's restore generation 3", raw)
	}
	if got := testutil.ToFloat64(metrics.CellAgentProtocolRefusals.WithLabelValues("cell-new-agent")); got != 0 {
		t.Fatalf("refusals counted for cell-new-agent: %v, want 0", got)
	}
}

// An agent of no protocol version (cellapi.LegacyAgentProtocol) is served while no restore is
// on record: every command it claims is at restore generation 1, which the release it writes
// without a generation reads as. Once one command it claimed is above 1, every command of the
// claim is given back with no delay, so the cell's upgraded agent claims them at once, and the
// agent gets 400 (#1309).
func TestGatewayServesAnAgentOfNoProtocolVersionOnlyWhileNoRestoreIsOnRecord(t *testing.T) {
	g := startGateway(t, registry{"cell-legacy": "active"})
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-legacy"))
	served := metrics.CellAgentLegacyClaims.WithLabelValues("cell-legacy")
	refusals := metrics.CellAgentProtocolRefusals.WithLabelValues("cell-legacy")
	servedBefore, refusedBefore := testutil.ToFloat64(served), testutil.ToFloat64(refusals)

	g.outbox.generations = []int64{1, 1}
	status, raw, err := g.claim(t, g.client(&cert), `{"batch":2}`)
	if err != nil || status != http.StatusOK {
		t.Fatalf("claim of no version, no restore on record: %d %s, %v, want 200", status, raw, err)
	}
	var body struct {
		Commands []struct {
			ID string `json:"id"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Commands) != 2 {
		t.Fatalf("claim response %s, want both commands", raw)
	}
	if got := g.outbox.recorded(); len(got) != 0 {
		t.Fatalf("replies %+v to a claim served, want none", got)
	}
	if got := testutil.ToFloat64(served) - servedBefore; got != 1 {
		t.Fatalf("legacy claims counted: %v, want 1", got)
	}

	g.outbox.generations = []int64{1, 2}
	status, raw, err = g.claim(t, g.client(&cert), `{"batch":2}`)
	if err != nil || status != http.StatusBadRequest || !strings.Contains(string(raw), "upgrade the cell's delivery agent") {
		t.Fatalf("claim of no version, a restore on record: %d %s, %v, want 400 naming the upgrade", status, raw, err)
	}
	const reason = "the cell's agent sends no protocol version and a restore is on record"
	want := []any{
		deferCall{ports.DeliveryClaim{CellID: "cell-legacy", CommandID: "c-0", ClaimID: "claim-0"}, 0, reason},
		deferCall{ports.DeliveryClaim{CellID: "cell-legacy", CommandID: "c-1", ClaimID: "claim-1"}, 0, reason},
	}
	if got := g.outbox.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("replies %+v, want every claimed command given back with no delay %+v", got, want)
	}
	if got := testutil.ToFloat64(refusals) - refusedBefore; got != 1 {
		t.Fatalf("refusals counted: %v, want 1", got)
	}
	if got := testutil.ToFloat64(served) - servedBefore; got != 1 {
		t.Fatalf("legacy claims counted: %v, want 1, the refused claim not among them", got)
	}
}
