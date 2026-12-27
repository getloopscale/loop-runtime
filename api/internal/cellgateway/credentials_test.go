// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway_test

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/cellgateway"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

// The issuer rotates the cell CA by replacing the bundle file: the next handshake trusts
// the new bundle and nothing else, and a bundle that does not load refuses every
// handshake until it is fixed.
func TestGatewayTrustsTheClientCABundleOnDisk(t *testing.T) {
	g := startGateway(t, registry{"cell-0": "active"})
	oldCert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	next := cellapitest.NewCA(t, "cells-next")
	newCert, _, _ := next.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
	status := func(c *http.Client) int {
		t.Helper()
		status, _, err := g.claim(t, c, `{"batch":1,"protocol_version":2}`)
		if err != nil {
			return 0
		}
		return status
	}
	if got := status(g.client(&newCert)); got != 0 {
		t.Fatalf("certificate of the next CA before the rotation: status %d, want the handshake refused", got)
	}
	cellapitest.WriteFile(t, g.dir, "ca.crt", next.PEM)
	if got := status(g.client(&newCert)); got != http.StatusOK {
		t.Fatalf("certificate of the next CA after the rotation: status %d, want 200", got)
	}
	if got := status(g.client(&oldCert)); got != 0 {
		t.Fatalf("certificate of the old CA after the rotation: status %d, want the handshake refused", got)
	}
	cellapitest.WriteFile(t, g.dir, "ca.crt", []byte("not a bundle"))
	for attempt := 1; attempt <= 2; attempt++ {
		if got := status(g.client(&newCert)); got != 0 {
			t.Fatalf("with a broken bundle, handshake %d: status %d, want it refused", attempt, got)
		}
	}
}

// A rotation can leave the bundle with the same size and the same modification time, when
// it lands in the same tick of the file clock: the gateway tells the bundles apart by what
// they hold, so the CA that left is no longer trusted.
func TestGatewayReloadsABundleThatKeptItsSizeAndTime(t *testing.T) {
	dir := t.TempDir()
	server := cellapitest.NewCA(t, "server")
	_, certPEM, keyPEM := server.Issue(t, cellapitest.ServerLeaf())
	old, next := cellapitest.NewCA(t, "cells"), cellapitest.NewCA(t, "cells-next")
	// Trailing newlines after the PEM block load the same; they make the two bundles one size.
	size := max(len(old.PEM), len(next.PEM))
	padded := func(pemBytes []byte) []byte {
		return append(bytes.Clone(pemBytes), bytes.Repeat([]byte("\n"), size-len(pemBytes))...)
	}
	bundle := cellapitest.WriteFile(t, dir, "ca.crt", padded(old.PEM))
	creds := &cellgateway.FileCredentials{
		CertFile:     cellapitest.WriteFile(t, dir, "tls.crt", certPEM),
		KeyFile:      cellapitest.WriteFile(t, dir, "tls.key", keyPEM),
		ClientCAFile: bundle,
	}
	if err := creds.Load(); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(bundle)
	if err != nil {
		t.Fatal(err)
	}
	cellapitest.WriteFile(t, dir, "ca.crt", padded(next.PEM))
	if err := os.Chtimes(bundle, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("the rotated bundle is %d bytes at %v, want the %d bytes at %v of the first", after.Size(), after.ModTime(), before.Size(), before.ModTime())
	}
	pool, err := creds.ClientCAs()
	if err != nil {
		t.Fatal(err)
	}
	trusted := func(ca *cellapitest.CA) bool {
		t.Helper()
		cert, _, _ := ca.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		return err == nil
	}
	if trusted(old) {
		t.Error("a certificate of the CA that left the bundle is still trusted")
	}
	if !trusted(next) {
		t.Error("a certificate of the CA now in the bundle is not trusted")
	}
}

// A gateway whose files do not load does not start.
func TestGatewayCredentialsThatDoNotLoadStopTheStart(t *testing.T) {
	dir := t.TempDir()
	ca := cellapitest.NewCA(t, "server")
	_, certPEM, keyPEM := ca.Issue(t, cellapitest.ServerLeaf())
	cert := cellapitest.WriteFile(t, dir, "tls.crt", certPEM)
	key := cellapitest.WriteFile(t, dir, "tls.key", keyPEM)
	bundle := cellapitest.WriteFile(t, dir, "ca.crt", ca.PEM)
	empty := cellapitest.WriteFile(t, dir, "empty.crt", []byte("no PEM here"))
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
	cert, _, _ := g.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0"))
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
