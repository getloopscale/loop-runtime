// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// DatabaseAccessEnv says how the suite reaches a customer database: "public", at the address
// the console hands out, or "pooler@<kubectl context>", through a port-forward to the pooler of
// its cluster, where the environment has no public database entry.
const DatabaseAccessEnv = "LOOP_RUNTIME_DOGFOOD_DB_ACCESS"

const (
	tenantDatabasesNamespace = "loop-runtime-tenant-databases"
	tenantPoolerService      = "service/tenant-postgres-1-pooler"
	// With no public certificate the pooler presents its cluster's own, which names the
	// cluster's services and not the pooler's.
	tenantPoolerServerName = "tenant-postgres-1-rw.loop-runtime-tenant-databases.svc.cluster.local"
	// The copy loopdatabases reads, which holds the certificate and not the authority's key.
	tenantCANamespace = "loop-runtime-data-plane"
	tenantCASecret    = "tenant-postgres-1-ca" // #nosec G101 -- the name of a Secret, not a credential
)

// ConnectDatabase opens cfg's session the way access (the value of DatabaseAccessEnv) says. The
// role, the password and the database are the customer's either way, and so is TLS with the
// server's certificate checked.
func ConnectDatabase(ctx context.Context, access string, cfg *pgx.ConnConfig) (*pgx.Conn, error) {
	if access == "public" {
		return pgx.ConnectConfig(ctx, cfg)
	}
	kubeContext, ok := strings.CutPrefix(access, "pooler@")
	if !ok || kubeContext == "" {
		return nil, fmt.Errorf("%s is %q: it must be public or pooler@<kubectl context>", DatabaseAccessEnv, access)
	}
	roots, err := tenantCA(ctx, kubeContext)
	if err != nil {
		return nil, err
	}
	// The forward lives as long as ctx, which outlives the session.
	address, err := forwardService(ctx, kubeContext, tenantDatabasesNamespace, tenantPoolerService, 5432)
	if err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return nil, err
	}
	cfg.Host, cfg.Port = host, uint16(number)
	cfg.TLSConfig = &tls.Config{RootCAs: roots, ServerName: tenantPoolerServerName, MinVersion: tls.VersionTLS12}
	return pgx.ConnectConfig(ctx, cfg)
}

// tenantCA is the authority that signs the certificate of the customers' cluster.
func tenantCA(ctx context.Context, kubeContext string) (*x509.CertPool, error) {
	out, err := exec.CommandContext(ctx, "kubectl", "--context", kubeContext, "-n", tenantCANamespace,
		"get", "secret", tenantCASecret, "-o", `jsonpath={.data.ca\.crt}`).Output()
	if err != nil {
		return nil, fmt.Errorf("read the CA of the customers' cluster on %s: %w", kubeContext, err)
	}
	certificate, err := base64.StdEncoding.DecodeString(string(out))
	if err != nil {
		return nil, fmt.Errorf("decode the CA of the customers' cluster: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certificate) {
		return nil, fmt.Errorf("the Secret %s/%s holds no certificate", tenantCANamespace, tenantCASecret)
	}
	return roots, nil
}
