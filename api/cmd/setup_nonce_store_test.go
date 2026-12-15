// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/getloopscale/contracts/serviceauth"
)

// TestSetupServiceAuthNonceStore_DefaultsToInMemory — when no Redis
// env var is configured, the bootstrap installs the in-memory store.
// This is the dev / single-replica default; production must override.
func TestSetupServiceAuthNonceStore_DefaultsToInMemory(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR", "")

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	store, err := setupServiceAuthNonceStore(logger)
	if err != nil {
		t.Fatalf("setupServiceAuthNonceStore: %v", err)
	}

	// The in-memory store is a *InMemoryNonceStore concrete type.
	// Type-assert to confirm operator did NOT accidentally end up
	// with a nil store (which would panic on first Claim).
	if _, ok := store.(*serviceauth.InMemoryNonceStore); !ok {
		t.Fatalf("expected InMemoryNonceStore default, got %T", store)
	}
}

// The shared store is reached over TLS, with the server's certificate checked against the
// authority the operator names.
func TestServiceAuthNonceStoreIsSharedOverVerifiedTLS(t *testing.T) {
	serverTLS, caFile := storeCertificate(t)
	srv := miniredis.NewMiniRedis()
	if err := srv.StartTLS(serverTLS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR", srv.Addr())
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE", caFile)

	a, err := setupServiceAuthNonceStore(quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	b, err := setupServiceAuthNonceStore(quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Claim(t.Context(), "u-1", "nonce"); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if err := b.Claim(t.Context(), "u-1", "nonce"); !errors.Is(err, serviceauth.ErrNonceReused) {
		t.Errorf("second claim through another client: %v, want ErrNonceReused", err)
	}
}

func TestServiceAuthNonceStoreRefusesAServerItCannotVerify(t *testing.T) {
	serverTLS, _ := storeCertificate(t)
	_, otherCA := storeCertificate(t)
	overTLS := miniredis.NewMiniRedis()
	if err := overTLS.StartTLS(serverTLS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(overTLS.Close)
	for name, c := range map[string]struct{ addr, caFile string }{
		"no TLS":               {miniredis.RunT(t).Addr(), ""},
		"unknown authority":    {overTLS.Addr(), ""},
		"another authority":    {overTLS.Addr(), otherCA},
		"authority not there":  {overTLS.Addr(), "/nonexistent/ca.pem"},
		"address without port": {"valkey", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR", c.addr)
			t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE", c.caFile)
			if store, err := setupServiceAuthNonceStore(quietLogger()); err == nil {
				t.Errorf("got a %T, want a refusal to boot", store)
			}
		})
	}
}

// The password arrives from a Secret: an empty or a stale one must stop the boot, and say so.
func TestServiceAuthNonceStoreRefusesToBootWithoutItsPassword(t *testing.T) {
	serverTLS, caFile := storeCertificate(t)
	srv := miniredis.NewMiniRedis()
	srv.RequireAuth("the-token")
	if err := srv.StartTLS(serverTLS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR", srv.Addr())
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE", caFile)
	for name, c := range map[string]struct{ password, want string }{
		"empty": {"", "NOAUTH"},
		"wrong": {"another-token", "WRONGPASS"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_PASSWORD", c.password)
			_, err := setupServiceAuthNonceStore(quietLogger())
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "service-auth nonce store") {
				t.Errorf("setup returned %v, want a refusal that names the store and holds %s", err, c.want)
			}
		})
	}
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_PASSWORD", "the-token")
	if _, err := setupServiceAuthNonceStore(quietLogger()); err != nil {
		t.Errorf("the right password is refused: %v", err)
	}
}

// storeCertificate returns a server certificate for 127.0.0.1 and the PEM file of the
// authority that issued it, which is itself.
func storeCertificate(t *testing.T) (*tls.Config, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "store"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, caFile
}

// Falling back to a per-process store when Redis is unreachable at boot would
// run every replica for its whole lifetime without that protection while the
// operator believes it is on. Configured-but-unreachable is a boot failure, the
// same class as ErrDatabaseURLNotSet; the orchestrator restarts the pod until
// Redis answers. A Redis outage during a request already fails closed.
func TestSetupServiceAuthNonceStore_RedisUnreachableRefusesToBoot(t *testing.T) {
	t.Setenv("LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR", "127.0.0.1:1") // closed port

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if store, err := setupServiceAuthNonceStore(logger); err == nil {
		t.Fatalf("a configured but unreachable Redis must fail the boot, got %T", store)
	}
}
