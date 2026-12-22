// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/api/internal/cellgateway/cellgatewaytest"
)

// The issuer rotates the cell CA by replacing the bundle file: the next handshake trusts
// the new bundle and nothing else, and a bundle that does not load refuses every
// handshake until it is fixed.
func TestGatewayTrustsTheClientCABundleOnDisk(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	oldCert, _, _ := g.cellCA.Issue(t, cellgatewaytest.CellLeaf(trustDomain, "cell-0"))
	next := cellgatewaytest.NewCA(t, "cells-next")
	newCert, _, _ := next.Issue(t, cellgatewaytest.CellLeaf(trustDomain, "cell-0"))
	status := func(c *http.Client) int {
		t.Helper()
		status, _, err := g.claim(t, c, `{"batch":1}`)
		if err != nil {
			return 0
		}
		return status
	}
	if got := status(g.client(&newCert)); got != 0 {
		t.Fatalf("certificate of the next CA before the rotation: status %d, want the handshake refused", got)
	}
	cellgatewaytest.WriteFile(t, g.dir, "ca.crt", next.PEM)
	if got := status(g.client(&newCert)); got != http.StatusOK {
		t.Fatalf("certificate of the next CA after the rotation: status %d, want 200", got)
	}
	if got := status(g.client(&oldCert)); got != 0 {
		t.Fatalf("certificate of the old CA after the rotation: status %d, want the handshake refused", got)
	}
	cellgatewaytest.WriteFile(t, g.dir, "ca.crt", []byte("not a bundle"))
	for attempt := 1; attempt <= 2; attempt++ {
		if got := status(g.client(&newCert)); got != 0 {
			t.Fatalf("with a broken bundle, handshake %d: status %d, want it refused", attempt, got)
		}
	}
}

// A gateway whose files do not load does not start.
func TestGatewayCredentialsThatDoNotLoadStopTheStart(t *testing.T) {
	dir := t.TempDir()
	ca := cellgatewaytest.NewCA(t, "server")
	_, certPEM, keyPEM := ca.Issue(t, cellgatewaytest.ServerLeaf())
	cert := cellgatewaytest.WriteFile(t, dir, "tls.crt", certPEM)
	key := cellgatewaytest.WriteFile(t, dir, "tls.key", keyPEM)
	bundle := cellgatewaytest.WriteFile(t, dir, "ca.crt", ca.PEM)
	empty := cellgatewaytest.WriteFile(t, dir, "empty.crt", []byte("no PEM here"))
	for name, c := range map[string]*cellgateway.FileCredentials{
		"missing key":  {CertFile: cert, KeyFile: dir + "/absent.key", ClientCAFile: bundle},
		"key mismatch": {CertFile: cert, KeyFile: bundle, ClientCAFile: bundle},
		"empty bundle": {CertFile: cert, KeyFile: key, ClientCAFile: empty},
	} {
		if err := c.Load(); err == nil {
			t.Errorf("%s: Load succeeded", name)
		}
	}
	if err := (&cellgateway.FileCredentials{CertFile: cert, KeyFile: key, ClientCAFile: bundle}).Load(); err != nil {
		t.Fatal(err)
	}
}

// No connection resumes a session: each one presents and verifies its certificate, so a
// rotation or an expiry is never skipped by a session ticket.
func TestGatewayVerifiesEveryConnectionAnew(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	cert, _, _ := g.cellCA.Issue(t, cellgatewaytest.CellLeaf(trustDomain, "cell-0"))
	roots := x509.NewCertPool()
	roots.AddCert(g.serverCA.Cert)
	cache := tls.NewLRUClientSessionCache(4)
	host := strings.TrimPrefix(g.url, "https://")
	for attempt := 1; attempt <= 2; attempt++ {
		conn, err := tls.Dial("tcp", host, &tls.Config{
			RootCAs: roots, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
			ClientSessionCache: cache, ServerName: "127.0.0.1",
		})
		if err != nil {
			t.Fatal(err)
		}
		// TLS 1.3 tickets arrive after the handshake: a read lets the client take them.
		if _, err := conn.Write([]byte("POST /v1/cell/commands/claim HTTP/1.1\r\nHost: x\r\nContent-Length: 11\r\nConnection: close\r\n\r\n{\"batch\":1}")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(conn); err != nil {
			t.Fatal(err)
		}
		if conn.ConnectionState().DidResume {
			t.Fatalf("connection %d resumed a session", attempt)
		}
		conn.Close()
	}
}
