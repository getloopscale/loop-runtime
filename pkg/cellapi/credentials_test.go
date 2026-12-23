// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"github.com/getloopscale/loop-runtime/pkg/cellapi/cellapitest"
)

func (g *gateway) claimedAs(t *testing.T, c *cellapi.Client) (string, error) {
	t.Helper()
	before := len(g.requests())
	_, err := c.Claim(context.Background(), 1)
	got := g.requests()
	if len(got) == before {
		return "", err
	}
	return got[len(got)-1].cellURI, err
}

// The cell's certificate is replaced by rename, as the issuer rotates it: the next request
// presents the new one.
func TestFileCredentialsPresentTheCertificateOnDisk(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	g.answer("/v1/cell/commands/claim", http.StatusOK, `{"commands":[]}`)
	c := p.client(t, g, 1<<20)
	if got, err := g.claimedAs(t, c); err != nil || got != "spiffe://cells.test/cell/cell-0" {
		t.Fatalf("first claim as %q, %v", got, err)
	}
	_, certPEM, keyPEM := p.cellCA.Issue(t, cellapitest.CellLeaf(trustDomain, "cell-0-rotated"))
	cellapitest.WriteFile(t, p.dir, "tls.key", keyPEM)
	cellapitest.WriteFile(t, p.dir, "tls.crt", certPEM)
	if got, err := g.claimedAs(t, c); err != nil || got != "spiffe://cells.test/cell/cell-0-rotated" {
		t.Fatalf("claim after the rotation as %q, %v, want the new certificate", got, err)
	}
}

// The client trusts the gateway only through the server CA bundle on disk now.
func TestFileCredentialsTrustTheServerCABundleOnDisk(t *testing.T) {
	p := newPKI(t, "cell-0")
	next := cellapitest.NewCA(t, "next server CA")
	// The gateway serves a certificate of a CA the bundle does not hold yet.
	g := p.startGateway(t, func(cfg *tls.Config) {
		pair, _, _ := next.Issue(t, cellapitest.ServerLeaf())
		cfg.Certificates = []tls.Certificate{pair}
	})
	g.answer("/v1/cell/commands/claim", http.StatusOK, `{"commands":[]}`)
	c := p.client(t, g, 1<<20)
	if got, err := g.claimedAs(t, c); !errors.Is(err, cellapi.ErrUnavailable) || got != "" {
		t.Fatalf("claim to a gateway of another CA reached it as %q, %v, want the handshake refused", got, err)
	}
	cellapitest.WriteFile(t, p.dir, "ca.crt", append(append([]byte{}, p.serverCA.PEM...), next.PEM...))
	if got, err := g.claimedAs(t, c); err != nil || got == "" {
		t.Fatalf("claim after the bundle holds the new CA: %q, %v", got, err)
	}
	cellapitest.WriteFile(t, p.dir, "ca.crt", p.serverCA.PEM)
	if got, err := g.claimedAs(t, c); !errors.Is(err, cellapi.ErrUnavailable) || got != "" {
		t.Fatalf("claim after the new CA left the bundle reached it as %q, %v, want the handshake refused", got, err)
	}
}

// The client speaks TLS 1.3 only.
func TestFileCredentialsRefuseTLS12(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, func(cfg *tls.Config) {
		cfg.MinVersion, cfg.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	})
	g.answer("/v1/cell/commands/claim", http.StatusOK, `{"commands":[]}`)
	if got, err := g.claimedAs(t, p.client(t, g, 1<<20)); !errors.Is(err, cellapi.ErrUnavailable) || got != "" {
		t.Fatalf("claim over TLS 1.2 reached the gateway as %q, %v", got, err)
	}
}

// A file that does not load stops the start, and fails every request until it loads.
func TestFileCredentialsThatDoNotLoadFailTheRequest(t *testing.T) {
	p := newPKI(t, "cell-0")
	g := p.startGateway(t, nil)
	g.answer("/v1/cell/commands/claim", http.StatusOK, `{"commands":[]}`)
	c := p.client(t, g, 1<<20)
	if err := p.creds.Load(); err != nil {
		t.Fatalf("Load = %v", err)
	}
	good, err := os.ReadFile(p.creds.ServerCAFile)
	if err != nil {
		t.Fatal(err)
	}
	cellapitest.WriteFile(t, p.dir, "ca.crt", []byte("no certificate here"))
	if err := p.creds.Load(); !errors.Is(err, cellapi.ErrNoServerCA) {
		t.Fatalf("Load with an empty bundle = %v, want ErrNoServerCA", err)
	}
	if got, err := g.claimedAs(t, c); err == nil || got != "" {
		t.Fatalf("claim with an empty bundle reached the gateway as %q, %v", got, err)
	}
	cellapitest.WriteFile(t, p.dir, "ca.crt", good)
	if got, err := g.claimedAs(t, c); err != nil || got == "" {
		t.Fatalf("claim after the bundle loads again: %q, %v", got, err)
	}
	missing := &cellapi.FileCredentials{CertFile: p.creds.CertFile, KeyFile: filepath.Join(p.dir, "missing.key"), ServerCAFile: p.creds.ServerCAFile}
	if err := missing.Load(); err == nil {
		t.Fatal("Load with a missing key succeeded")
	}
}
