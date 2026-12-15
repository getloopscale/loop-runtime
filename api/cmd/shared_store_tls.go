// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
)

// sharedStoreTLS is the TLS client configuration for the Redis or Valkey at addr
// (host:port). The server's certificate is always verified, for that host, against the
// authority in the PEM file that caFileEnv names, or the system roots when it is empty.
func sharedStoreTLS(addr, caFileEnv string) (*tls.Config, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("store address %q is not host:port: %w", addr, err)
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	caFile := os.Getenv(caFileEnv)
	if caFile == "" {
		return config, nil
	}
	// The path is the operator's: the mount of a ConfigMap the chart names.
	pem, err := os.ReadFile(caFile) // #nosec G304
	if err != nil {
		return nil, fmt.Errorf("%s: %w", caFileEnv, err)
	}
	config.RootCAs = x509.NewCertPool()
	if !config.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s=%s holds no PEM certificate", caFileEnv, caFile)
	}
	return config, nil
}
