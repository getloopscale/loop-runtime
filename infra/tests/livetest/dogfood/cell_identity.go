// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

// The cell identity journey's reads (#1094): the certificates cert-manager wrote for the cell
// gateway and the cells' delivery agents, the gateway's record of each cell connection, and
// the renewal `cmctl renew` asks for. A Secret is read one certificate field at a time; the
// journey never reads a private key.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	// CellIdentityCellsEnv names the cells that deliver by operator, with a client certificate
	// of their own (cellIdentity.cells of the environment).
	CellIdentityCellsEnv = "LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_CELLS"
	// CellIdentityTrustDomainEnv is the trust domain of the cells' SPIFFE IDs.
	CellIdentityTrustDomainEnv = "LOOP_RUNTIME_DOGFOOD_CELL_IDENTITY_TRUST_DOMAIN"

	// The names the charts give them (loop-runtime-api cellGateway, loop-runtime-admission-policies
	// cellDelivery.agent).
	CellGatewayService       = "loop-runtime-cell-gateway"
	CellGatewayTLSSecret     = "loop-runtime-cell-gateway-tls"
	CellGatewayServerName    = "loop-runtime-cell-gateway.loop-runtime-system.svc"
	CellCredentialsSecret    = "loop-runtime-cell-delivery-credentials"
	DeliveryAgentDeployment  = "loop-runtime-delivery-agent"
	PlatformNamespace        = "loop-runtime-system"
	cellGatewayConnectionMsg = "cell gateway: cell connected"
)

// ReadCertificateSecret reads tls.crt and ca.crt of a certificate Secret: the leaf and the CA
// bundle. It asks for those two fields alone.
func ReadCertificateSecret(ctx context.Context, kubectl Kubectl, kubeContext, namespace, name string) (*x509.Certificate, []*x509.Certificate, error) {
	field := func(key string) ([]*x509.Certificate, error) {
		out, err := kubectl(ctx, "--context", kubeContext, "-n", namespace, "get", "secret", name,
			"-o", `jsonpath={.data.`+strings.ReplaceAll(key, ".", `\.`)+`}`)
		if err != nil {
			return nil, fmt.Errorf("%s: read %s of Secret %s/%s: %w", kubeContext, key, namespace, name, err)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
		if err != nil {
			return nil, fmt.Errorf("%s: %s of Secret %s/%s is not base64: %w", kubeContext, key, namespace, name, err)
		}
		var certs []*x509.Certificate
		for block, rest := pem.Decode(raw); block != nil; block, rest = pem.Decode(rest) {
			if block.Type != "CERTIFICATE" {
				continue
			}
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("%s: %s of Secret %s/%s: %w", kubeContext, key, namespace, name, err)
			}
			certs = append(certs, cert)
		}
		return certs, nil
	}
	leaves, err := field("tls.crt")
	if err != nil {
		return nil, nil, err
	}
	if len(leaves) == 0 {
		return nil, nil, fmt.Errorf("%s: Secret %s/%s holds no certificate in tls.crt", kubeContext, namespace, name)
	}
	cas, err := field("ca.crt")
	if err != nil {
		return nil, nil, err
	}
	return leaves[0], cas, nil
}

// CheckCellCertificate says why the gateway would refuse leaf as cell cellID's, or nil: it
// must name spiffe://<trustDomain>/cell/<cellID> and nothing else, be for client auth alone,
// not be a CA, and chain directly to a CA of cas.
func CheckCellCertificate(leaf *x509.Certificate, cas []*x509.Certificate, trustDomain, cellID string) error {
	want := "spiffe://" + trustDomain + "/cell/" + cellID
	var problems []string
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != want {
		problems = append(problems, fmt.Sprintf("names %v, want %s alone", leaf.URIs, want))
	}
	if len(leaf.DNSNames)+len(leaf.IPAddresses)+len(leaf.EmailAddresses) > 0 {
		problems = append(problems, fmt.Sprintf("also names %v %v %v", leaf.DNSNames, leaf.IPAddresses, leaf.EmailAddresses))
	}
	if len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		problems = append(problems, fmt.Sprintf("extended key usages %v, want client auth alone", leaf.ExtKeyUsage))
	}
	if leaf.IsCA {
		problems = append(problems, "is a CA")
	}
	if len(cas) == 0 {
		problems = append(problems, "comes with no CA")
	} else {
		roots := x509.NewCertPool()
		for _, ca := range cas {
			roots.AddCert(ca)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			problems = append(problems, "does not chain to its CA: "+err.Error())
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("the certificate %s of %s %s", SerialHex(leaf), cellID, strings.Join(problems, "; "))
	}
	return nil
}

// SerialHex is a certificate's serial as the gateway logs it.
func SerialHex(cert *x509.Certificate) string {
	return fmt.Sprintf("%X", cert.SerialNumber)
}

// GatewayConnection is one "cell connected" line of the API's log.
type GatewayConnection struct {
	Time   time.Time
	CellID string
	Serial string
}

// GatewayConnections reads the cell connections from the API's JSON log.
func GatewayConnections(logs string) []GatewayConnection {
	var found []GatewayConnection
	scanner := bufio.NewScanner(strings.NewReader(logs))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		var line struct {
			Time   time.Time `json:"time"`
			Msg    string    `json:"msg"`
			CellID string    `json:"cell_id"`
			Serial string    `json:"cert_serial"`
		}
		if json.Unmarshal(scanner.Bytes(), &line) != nil || line.Msg != cellGatewayConnectionMsg {
			continue
		}
		found = append(found, GatewayConnection{Time: line.Time, CellID: line.CellID, Serial: line.Serial})
	}
	return found
}

// RenewCertificate asks cert-manager to issue the Certificate again now, as `cmctl renew`
// does: it sets the Issuing condition to True in place of the one the status has, on the
// version it read, so a concurrent change of the status is refused instead of overwritten.
func RenewCertificate(ctx context.Context, kubectl Kubectl, kubeContext, namespace, name string, now time.Time) error {
	out, err := kubectl(ctx, "--context", kubeContext, "-n", namespace, "get", "certificate", name, "-o", "json")
	if err != nil {
		return fmt.Errorf("%s: read Certificate %s/%s: %w", kubeContext, namespace, name, err)
	}
	var current struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Status struct {
			Conditions []map[string]any `json:"conditions"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &current); err != nil {
		return fmt.Errorf("%s: Certificate %s/%s is not JSON: %w", kubeContext, namespace, name, err)
	}
	conditions := []map[string]any{}
	for _, c := range current.Status.Conditions {
		if c["type"] != "Issuing" {
			conditions = append(conditions, c)
		}
	}
	conditions = append(conditions, map[string]any{
		"type": "Issuing", "status": "True", "reason": "ManuallyTriggered",
		"message":            "Certificate re-issuance manually triggered by the cell identity journey",
		"lastTransitionTime": now.UTC().Format(time.RFC3339),
	})
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"resourceVersion": current.Metadata.ResourceVersion},
		"status":   map[string]any{"conditions": conditions},
	})
	if err != nil {
		return err
	}
	if _, err := kubectl(ctx, "--context", kubeContext, "-n", namespace, "patch", "certificate", name,
		"--subresource=status", "--type=merge", "-p", string(patch)); err != nil {
		return fmt.Errorf("%s: renew Certificate %s/%s: %w", kubeContext, namespace, name, err)
	}
	return nil
}

// ServedCertificate is the certificate the server at address presents for serverName,
// verified against roots. The gateway then asks for a client certificate the journey does not
// send and refuses the connection; the certificate was read and verified before that.
func ServedCertificate(ctx context.Context, address, serverName string, roots *x509.CertPool) (*x509.Certificate, error) {
	var served *x509.Certificate
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{
		ServerName: serverName, RootCAs: roots, MinVersion: tls.VersionTLS12,
		// Runs after the chain and the name were verified, before the client's certificate is asked for.
		VerifyConnection: func(state tls.ConnectionState) error {
			served = state.PeerCertificates[0]
			return nil
		},
	}}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if conn != nil {
		_ = conn.Close()
	}
	if served != nil {
		return served, nil
	}
	if err == nil {
		err = errors.New("the handshake ended with no certificate")
	}
	return nil, fmt.Errorf("the certificate %s serves at %s: %w", serverName, address, err)
}
