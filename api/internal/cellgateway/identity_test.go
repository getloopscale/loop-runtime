// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellgateway

import (
	"crypto/x509"
	"errors"
	"net/url"
	"testing"
)

func certWithURIs(t *testing.T, uris ...string) *x509.Certificate {
	t.Helper()
	c := &x509.Certificate{}
	for _, raw := range uris {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		c.URIs = append(c.URIs, u)
	}
	return c
}

// A certificate names a cell only through its one URI SAN in the trust domain's cell path.
func TestCellIdentityOfNamesOnlyTheOneCellOfTheTrustDomain(t *testing.T) {
	got, err := CellIdentityOf(certWithURIs(t, "spiffe://cells.example/cell/cell-0"), "cells.example")
	if err != nil || got.CellID != "cell-0" {
		t.Fatalf("CellIdentityOf = %+v, %v, want cell-0", got, err)
	}
	refused := map[string]*x509.Certificate{
		"no certificate":            nil,
		"no URI SAN":                certWithURIs(t),
		"two URI SANs":              certWithURIs(t, "spiffe://cells.example/cell/cell-0", "spiffe://cells.example/cell/cell-1"),
		"another scheme":            certWithURIs(t, "https://cells.example/cell/cell-0"),
		"another trust domain":      certWithURIs(t, "spiffe://other.example/cell/cell-0"),
		"a port":                    certWithURIs(t, "spiffe://cells.example:443/cell/cell-0"),
		"a user":                    certWithURIs(t, "spiffe://u@cells.example/cell/cell-0"),
		"a query":                   certWithURIs(t, "spiffe://cells.example/cell/cell-0?x=1"),
		"a fragment":                certWithURIs(t, "spiffe://cells.example/cell/cell-0#x"),
		"another path":              certWithURIs(t, "spiffe://cells.example/node/cell-0"),
		"no cell ID":                certWithURIs(t, "spiffe://cells.example/cell/"),
		"a nested path":             certWithURIs(t, "spiffe://cells.example/cell/cell-0/x"),
		"a cell ID off the pattern": certWithURIs(t, "spiffe://cells.example/cell/Cell-0"),
		"an escaped path":           certWithURIs(t, "spiffe://cells.example/cell/cell-0%2Fx"),
		"an escaped cell ID":        certWithURIs(t, "spiffe://cells.example/cell/cell%2D0"),
		"an opaque URI":             certWithURIs(t, "spiffe:cells.example/cell/cell-0"),
	}
	for name, cert := range refused {
		if got, err := CellIdentityOf(cert, "cells.example"); !errors.Is(err, ErrNoCellIdentity) {
			t.Errorf("%s: CellIdentityOf = %+v, %v, want ErrNoCellIdentity", name, got, err)
		}
	}
}
