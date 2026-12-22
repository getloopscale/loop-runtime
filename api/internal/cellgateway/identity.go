// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package cellgateway serves the cells' delivery agents over mutual TLS. A cell is known
// only by the identity its client certificate carries; nothing in a request can name
// another cell.
//
// The contract with the cell identity issuer (bootstrap, rotation and revocation, part (e)
// of #1094):
//
//   - A cell's certificate is an X.509 client certificate (extended key usage clientAuth)
//     issued by a CA in the bundle the gateway loads, with exactly one URI SAN,
//     spiffe://<trust domain>/cell/<cell ID>, and no other URI SAN.
//   - The gateway reads the bundle and its own key pair from files and reloads them when
//     they change, so the issuer rotates them by writing the files.
//   - The gateway checks, on every request, that the cell is registered and not retired.
//     Revoking one certificate, and closing the sessions it opened, is the issuer's part.
package cellgateway

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// The cell ID pattern of the cells table and of ClusterCredential.spec.cellID.
var cellIDPattern = regexp.MustCompile(`^cell-[a-z0-9-]+$`)

var (
	// ErrNoCellIdentity is returned for a certificate that does not name exactly one cell
	// of the trust domain.
	ErrNoCellIdentity = errors.New("the certificate does not name exactly one cell of the trust domain")
	// ErrCellNotServed is returned for a cell that is not registered, or is retired.
	ErrCellNotServed = errors.New("the cell is not registered or is retired")
)

// CellIdentity is the cell a verified certificate names.
type CellIdentity struct {
	CellID string
}

// CellIdentityOf reads the cell a certificate names: its one URI SAN must be
// spiffe://<trustDomain>/cell/<cell ID>. The chain is verified by the TLS handshake
// before this runs.
func CellIdentityOf(cert *x509.Certificate, trustDomain string) (CellIdentity, error) {
	if cert == nil {
		return CellIdentity{}, fmt.Errorf("%w: no certificate", ErrNoCellIdentity)
	}
	if len(cert.URIs) != 1 {
		return CellIdentity{}, fmt.Errorf("%w: %d URI SANs, want one", ErrNoCellIdentity, len(cert.URIs))
	}
	u := cert.URIs[0]
	cellID, ok := cellIDOf(u, trustDomain)
	if !ok {
		return CellIdentity{}, fmt.Errorf("%w: URI SAN %q is not spiffe://%s/cell/<cell ID>", ErrNoCellIdentity, u.String(), trustDomain)
	}
	return CellIdentity{CellID: cellID}, nil
}

func cellIDOf(u *url.URL, trustDomain string) (string, bool) {
	// Host holds the port too, and an opaque URI has no host, so the host check refuses
	// both. A SPIFFE ID carries no user, query, fragment or percent-encoding.
	if u.Scheme != "spiffe" || u.Host != trustDomain || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return "", false
	}
	cellID, ok := strings.CutPrefix(u.Path, "/cell/")
	return cellID, ok && cellIDPattern.MatchString(cellID)
}
