// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"context"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

// A cell certificate is a leaf the bundle's CA issued directly, for client authentication
// named in the certificate: a CA certificate, one that can sign certificates or CRLs, one
// without the clientAuth usage, or one that reaches the bundle through an intermediate the
// client sent could name any cell, and is refused.
func TestGatewayRefusesACertificateOutsideTheCellProfile(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	leaf := func(edit func(*cellapitest.Leaf)) cellapitest.Leaf {
		l := cellapitest.CellLeaf(trustDomain, "cell-0")
		edit(&l)
		return l
	}
	for name, l := range map[string]cellapitest.Leaf{
		"a CA": leaf(func(l *cellapitest.Leaf) {
			l.IsCA, l.KeyUsage = true, x509.KeyUsageCertSign|x509.KeyUsageDigitalSignature
		}),
		"a CA without key usages":  leaf(func(l *cellapitest.Leaf) { l.IsCA = true }),
		"able to sign":             leaf(func(l *cellapitest.Leaf) { l.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature }),
		"able to sign CRLs":        leaf(func(l *cellapitest.Leaf) { l.KeyUsage = x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature }),
		"without extended usages":  leaf(func(l *cellapitest.Leaf) { l.Usage = nil }),
		"for any extended usage":   leaf(func(l *cellapitest.Leaf) { l.Usage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} }),
		"for clientAuth and other": leaf(func(l *cellapitest.Leaf) { l.Usage = append(l.Usage, x509.ExtKeyUsageServerAuth) }),
	} {
		cert, _, _ := g.cellCA.Issue(t, l)
		status, _, err := g.claim(t, g.client(&cert), `{"batch":1,"protocol_version":2}`)
		if name == "for clientAuth and other" {
			if err != nil || status != http.StatusOK {
				t.Errorf("%s: %d, %v, want 200", name, status, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: status %d, want the handshake refused", name, status)
		}
	}
	// An intermediate under the bundle's CA signs a certificate for the cell, and the
	// client sends the intermediate with it.
	sub := g.cellCA.Intermediate(t, "sub")
	viaSub, _, _ := sub.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	viaSub.Certificate = append(viaSub.Certificate, sub.Cert.Raw)
	if status, _, err := g.claim(t, g.client(&viaSub), `{"batch":1,"protocol_version":2}`); err == nil {
		t.Errorf("through an intermediate: status %d, want the handshake refused", status)
	}
	// The client sends the bundle's CA after a leaf it issued: the leaf is not alone.
	withRoot, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	withRoot.Certificate = append(withRoot.Certificate, g.cellCA.Cert.Raw)
	if status, _, err := g.claim(t, g.client(&withRoot), `{"batch":1,"protocol_version":2}`); err == nil {
		t.Errorf("with the CA sent after the leaf: status %d, want the handshake refused", status)
	}
	if got := g.outbox.claimed(); len(got) != 1 {
		t.Fatalf("the outbox was asked for %v, want the one certificate in the profile", got)
	}
}

// countingClient is a client of the gateway that counts the connections it opens.
func (g *gateway) countingClient(t *testing.T, cellID string) (*http.Client, *atomic.Int32) {
	t.Helper()
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, cellID))
	c := g.client(&cert)
	dials := &atomic.Int32{}
	tr := c.Transport.(*http.Transport)
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	return c, dials
}

// A connection is served only while its certificate still chains to the bundle on disk:
// once the issuer takes the CA out of the bundle, the next request on a connection opened
// before is refused.
func TestGatewayStopsServingAConnectionWhoseCALeftTheBundle(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	c, dials := g.countingClient(t, "cell-0")
	if status, raw, err := g.claim(t, c, `{"batch":1,"protocol_version":2}`); err != nil || status != http.StatusOK {
		t.Fatalf("before the rotation: %d %s, %v", status, raw, err)
	}
	cellapitest.WriteFile(t, g.dir, "ca.crt", cellapitest.NewCA(t, "next").PEM)
	status, raw, err := g.claim(t, c, `{"batch":1,"protocol_version":2}`)
	if dials.Load() != 1 {
		t.Fatalf("the client opened %d connections, want the first one reused", dials.Load())
	}
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("after the CA left the bundle: %d %s, %v, want 401 on the open connection", status, raw, err)
	}
	if got := g.outbox.claimed(); len(got) != 1 {
		t.Fatalf("the outbox was asked for %v, want the claim before the rotation only", got)
	}
}

// The gateway serves the cell statuses it knows: active, draining and maintenance (the
// environments already in a cell under maintenance still need rollbacks and deletions).
// A status it does not know is refused, so a status added later starts refused.
func TestGatewayServesOnlyTheCellStatusesItKnows(t *testing.T) {
	g := startGateway(t, registry{"cell-maintenance": "maintenance", "cell-new-status": "quarantined", "cell-empty": ""})
	for cellID, want := range map[string]int{
		"cell-maintenance": http.StatusOK, "cell-new-status": http.StatusForbidden, "cell-empty": http.StatusForbidden,
	} {
		cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, cellID))
		if status, _, err := g.claim(t, g.client(&cert), `{"batch":1,"protocol_version":2}`); err != nil || status != want {
			t.Errorf("%s: %d, %v, want %d", cellID, status, err, want)
		}
	}
}

// A connection is served only while its certificate is valid: past its NotAfter, the next
// request on a connection opened before is refused.
func TestGatewayStopsServingAConnectionWhoseCertificateExpired(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	c, dials := g.countingClient(t, "cell-0")
	if status, raw, err := g.claim(t, c, `{"batch":1,"protocol_version":2}`); err != nil || status != http.StatusOK {
		t.Fatalf("before the expiry: %d %s, %v", status, raw, err)
	}
	g.clock.advance(2 * time.Hour)
	status, raw, err := g.claim(t, c, `{"batch":1,"protocol_version":2}`)
	if dials.Load() != 1 {
		t.Fatalf("the client opened %d connections, want the first one reused", dials.Load())
	}
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("after the expiry: %d %s, %v, want 401 on the open connection", status, raw, err)
	}
}

// The answer to the first request at the maximum connection age or past it closes the
// connection, and the next request opens a new one, with a new handshake.
func TestGatewayClosesAConnectionPastItsMaximumAge(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	c, dials := g.countingClient(t, "cell-0")
	// ask claims once and reports whether the gateway closed the connection after it.
	ask := func() bool {
		t.Helper()
		resp, err := c.Post(g.url+"/v1/cell/commands/claim", "application/json", strings.NewReader(`{"batch":1,"protocol_version":2}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("claim: %d", resp.StatusCode)
		}
		return resp.Close
	}
	if ask() {
		t.Fatal("a new connection was closed")
	}
	g.clock.advance(testMaxConnectionAge - time.Nanosecond)
	if closed := ask(); closed || dials.Load() != 1 {
		t.Fatalf("before the maximum age: close %v after %d connections, want the first one kept", closed, dials.Load())
	}
	g.clock.advance(time.Nanosecond)
	if !ask() {
		t.Fatal("at the maximum age the connection was kept")
	}
	if closed := ask(); closed || dials.Load() != 2 {
		t.Fatalf("after the close: close %v after %d connections, want a second one kept", closed, dials.Load())
	}
}

// A bundle that stops loading while a connection is open refuses that connection's next
// request as unavailable, rather than serving it with the bundle it no longer has.
func TestGatewayRefusesAnOpenConnectionWhenTheBundleDoesNotLoad(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	c, dials := g.countingClient(t, "cell-0")
	if status, raw, err := g.claim(t, c, `{"batch":1,"protocol_version":2}`); err != nil || status != http.StatusOK {
		t.Fatalf("before: %d %s, %v", status, raw, err)
	}
	cellapitest.WriteFile(t, g.dir, "ca.crt", []byte("not a bundle"))
	status, raw, err := g.claim(t, c, `{"batch":1,"protocol_version":2}`)
	if err != nil || status != http.StatusServiceUnavailable || dials.Load() != 1 {
		t.Fatalf("with a broken bundle: %d %s, %v after %d connections, want 503 on the open connection", status, raw, err, dials.Load())
	}
}

// The gateway does not start without the bundle to verify each request against, or with
// a maximum connection age below one second.
func TestGatewayRefusesAConfigWithoutPerRequestChecks(t *testing.T) {
	g := startGateway(t, registry{})
	base := cellgateway.Config{
		TrustDomain: trustDomain, ClientCAs: func() (*x509.CertPool, error) { return x509.NewCertPool(), nil },
		MaxConnectionAge: time.Second, Registry: registry{}, Outbox: g.outbox, Lease: time.Second, MaxBatch: 1,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if _, err := cellgateway.NewServer(base); err != nil {
		t.Fatalf("a config with every check: %v", err)
	}
	noBundle, young := base, base
	noBundle.ClientCAs = nil
	young.MaxConnectionAge = time.Second - time.Nanosecond
	for name, cfg := range map[string]cellgateway.Config{"no bundle": noBundle, "connections below one second": young} {
		if _, err := cellgateway.NewServer(cfg); err == nil {
			t.Errorf("%s: the server was built", name)
		}
	}
}
