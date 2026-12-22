// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway/cellgatewaytest"
)

// A cell certificate is a leaf the bundle's CA issued directly, for client authentication
// named in the certificate: a CA certificate, one that can sign certificates or CRLs, one
// without the clientAuth usage, or one that reaches the bundle through an intermediate the
// client sent could name any cell, and is refused.
func TestGatewayRefusesACertificateOutsideTheCellProfile(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	leaf := func(edit func(*cellgatewaytest.Leaf)) cellgatewaytest.Leaf {
		l := cellgatewaytest.CellLeaf(trustDomain, "cell-0")
		edit(&l)
		return l
	}
	for name, l := range map[string]cellgatewaytest.Leaf{
		"a CA": leaf(func(l *cellgatewaytest.Leaf) {
			l.IsCA, l.KeyUsage = true, x509.KeyUsageCertSign|x509.KeyUsageDigitalSignature
		}),
		"a CA without key usages":  leaf(func(l *cellgatewaytest.Leaf) { l.IsCA = true }),
		"able to sign":             leaf(func(l *cellgatewaytest.Leaf) { l.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature }),
		"able to sign CRLs":        leaf(func(l *cellgatewaytest.Leaf) { l.KeyUsage = x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature }),
		"without extended usages":  leaf(func(l *cellgatewaytest.Leaf) { l.Usage = nil }),
		"for any extended usage":   leaf(func(l *cellgatewaytest.Leaf) { l.Usage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} }),
		"for clientAuth and other": leaf(func(l *cellgatewaytest.Leaf) { l.Usage = append(l.Usage, x509.ExtKeyUsageServerAuth) }),
	} {
		cert, _, _ := g.cellCA.Issue(t, l)
		status, _, err := g.claim(t, g.client(&cert), `{"batch":1}`)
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
	viaSub, _, _ := sub.Issue(t, cellgatewaytest.CellLeaf(trustDomain, "cell-0"))
	viaSub.Certificate = append(viaSub.Certificate, sub.Cert.Raw)
	if status, _, err := g.claim(t, g.client(&viaSub), `{"batch":1}`); err == nil {
		t.Errorf("through an intermediate: status %d, want the handshake refused", status)
	}
	if got := g.outbox.claimed(); len(got) != 1 {
		t.Fatalf("the outbox was asked for %v, want the one certificate in the profile", got)
	}
}

// countingClient is a client of the gateway that counts the connections it opens.
func (g *gateway) countingClient(t *testing.T, cellID string) (*http.Client, *atomic.Int32) {
	t.Helper()
	cert, _, _ := g.cellCA.Issue(t, cellgatewaytest.CellLeaf(trustDomain, cellID))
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
	if status, raw, err := g.claim(t, c, `{"batch":1}`); err != nil || status != http.StatusOK {
		t.Fatalf("before the rotation: %d %s, %v", status, raw, err)
	}
	cellgatewaytest.WriteFile(t, g.dir, "ca.crt", cellgatewaytest.NewCA(t, "next").PEM)
	status, raw, err := g.claim(t, c, `{"batch":1}`)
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
		cert, _, _ := g.cellCA.Issue(t, cellgatewaytest.CellLeaf(trustDomain, cellID))
		if status, _, err := g.claim(t, g.client(&cert), `{"batch":1}`); err != nil || status != want {
			t.Errorf("%s: %d, %v, want %d", cellID, status, err, want)
		}
	}
}
