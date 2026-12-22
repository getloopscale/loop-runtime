// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package cellgateway serves the cells' delivery agents over mutual TLS. A cell is known
// only by the identity its client certificate carries; nothing in a request can name
// another cell.
//
// The contract with the cell identity issuer (bootstrap, rotation and revocation, part (e)
// of #1094):
//
//   - A cell's certificate is an X.509 leaf issued directly by a CA in the bundle the
//     gateway loads, sent alone (the gateway takes no intermediate from the client). It
//     names the extended key usage clientAuth, is not a CA and cannot sign certificates
//     or CRLs, and has exactly one URI SAN, spiffe://<trust domain>/cell/<cell ID>.
//   - The gateway reads the bundle and its own key pair from files and reloads them when
//     they change, so the issuer rotates them by writing the files.
//   - Every request, not only every connection, verifies the certificate again against
//     the bundle on disk at that moment, and checks that the cell's status is one the
//     gateway serves (active, draining or maintenance). A certificate that expired, or
//     whose CA left the bundle, is refused on a connection opened before. The answer to
//     the first request at or past the maximum connection age closes the connection, so
//     the next request makes a new handshake; an idle connection closes at the server's
//     idle timeout.
//   - Revoking one certificate before it expires, without taking its CA out of the
//     bundle, is the issuer's part: short-lived certificates, or a deny list the gateway
//     would read.
package cellgateway

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The cell ID pattern of the cells table and of ClusterCredential.spec.cellID.
var cellIDPattern = regexp.MustCompile(`^cell-[a-z0-9-]+$`)

var (
	// ErrNoCellIdentity is returned for a certificate that does not name exactly one cell
	// of the trust domain.
	ErrNoCellIdentity = errors.New("the certificate does not name exactly one cell of the trust domain")
	// ErrNotACellCertificate is returned for a client certificate outside the cell
	// profile, or that does not chain directly to the bundle at the moment of the check.
	ErrNotACellCertificate = errors.New("the client certificate is not a valid cell certificate")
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

// verifyCellCertificate checks the chain a client sent against roots at now: one leaf and
// nothing else, issued by a CA in roots, valid at now, naming clientAuth (Go takes a leaf
// without extended key usages as valid for any), not a CA and unable to sign certificates
// or CRLs. A leaf that could sign, or an intermediate the client sends, would let whoever
// holds it mint a certificate for any cell.
func verifyCellCertificate(chain []*x509.Certificate, roots *x509.CertPool, now time.Time) error {
	if len(chain) != 1 {
		return fmt.Errorf("%w: the client sent %d certificates, want the leaf alone", ErrNotACellCertificate, len(chain))
	}
	leaf := chain[0]
	switch {
	case leaf.IsCA:
		return fmt.Errorf("%w: the leaf is a CA", ErrNotACellCertificate)
	case leaf.KeyUsage&(x509.KeyUsageCertSign|x509.KeyUsageCRLSign) != 0:
		return fmt.Errorf("%w: the leaf can sign certificates or CRLs", ErrNotACellCertificate)
	case !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth):
		return fmt.Errorf("%w: the leaf does not name the clientAuth extended key usage", ErrNotACellCertificate)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return fmt.Errorf("%w: %w", ErrNotACellCertificate, err)
	}
	return nil
}
