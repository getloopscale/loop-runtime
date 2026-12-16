// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// poolerCertificate is a certificate for name, signed by itself, and its PEM.
func poolerCertificate(t *testing.T, name string) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// startPooler answers PostgreSQL clients over TLS with the error "reached the pooler", and
// returns its port.
func startPooler(t *testing.T, certificate tls.Certificate) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, err := io.ReadFull(conn, make([]byte, 8)); err != nil { // SSLRequest
					return
				}
				_, _ = conn.Write([]byte("S"))
				session := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
				if _, err := session.Read(make([]byte, 1024)); err != nil { // StartupMessage
					return
				}
				fields := "SFATAL\x00VFATAL\x00C28000\x00Mreached the pooler\x00\x00"
				_, _ = session.Write(append([]byte{'E', 0, 0, 0, byte(len(fields) + 4)}, fields...))
			}()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return port
}

// fakeKubectl puts a kubectl on PATH that hands out ca and forwards to port, and returns the
// file it records its arguments in.
func fakeKubectl(t *testing.T, ca []byte, port string) string {
	t.Helper()
	dir := t.TempDir()
	record := filepath.Join(dir, "calls")
	script := `#!/usr/bin/env bash
echo "$*" >>"` + record + `"
case "$*" in
  *port-forward*) echo "Forwarding from 127.0.0.1:` + port + ` -> 5432"; exec sleep 60 ;;
  *"get secret"*) printf %s "` + base64.StdEncoding.EncodeToString(ca) + `" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil { // #nosec G306 -- an executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return record
}

func customerConfig(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	// The address the console hands out, which resolves nowhere on preprod.
	cfg, err := pgx.ParseConfig("postgres://u@id.db.invalid:5432/db_x?sslmode=verify-full&connect_timeout=5")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestADatabaseIsReachedThroughThePoolerOfItsCluster(t *testing.T) {
	certificate, ca := poolerCertificate(t, tenantPoolerServerName)
	record := fakeKubectl(t, ca, startPooler(t, certificate))

	conn, err := ConnectDatabase(context.Background(), "pooler@core", customerConfig(t))
	if conn != nil {
		t.Fatal("the stand-in admits nobody")
	}
	var answer *pgconn.PgError
	if !errors.As(err, &answer) || answer.Message != "reached the pooler" {
		t.Fatalf("the client did not reach the pooler: %v", err)
	}
	calls, readErr := os.ReadFile(record)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(calls), "--context core -n loop-runtime-tenant-databases port-forward service/tenant-postgres-1-pooler :5432") {
		t.Errorf("kubectl was asked:\n%s", calls)
	}
}

func TestAPoolerWithAnotherAuthoritysCertificateIsRefused(t *testing.T) {
	certificate, _ := poolerCertificate(t, tenantPoolerServerName)
	_, otherCA := poolerCertificate(t, tenantPoolerServerName)
	fakeKubectl(t, otherCA, startPooler(t, certificate))

	_, err := ConnectDatabase(context.Background(), "pooler@core", customerConfig(t))
	var untrusted x509.UnknownAuthorityError
	if !errors.As(err, &untrusted) {
		t.Fatalf("want the certificate refused, got %v", err)
	}
}

func TestDatabaseAccessHasNoDefault(t *testing.T) {
	for _, access := range []string{"", "pooler", "pooler@", "somewhere"} {
		if _, err := ConnectDatabase(context.Background(), access, customerConfig(t)); err == nil || !strings.Contains(err.Error(), DatabaseAccessEnv) {
			t.Errorf("%q was accepted: %v", access, err)
		}
	}
}
