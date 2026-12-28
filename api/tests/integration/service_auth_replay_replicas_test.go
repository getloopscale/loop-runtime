// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/contracts/serviceauth"
)

const (
	valkeyImage    = "mirror.gcr.io/valkey/valkey:8.1@sha256:d7fbb828d41b0d6859be1f33d53f65b5f7c3f07a4052e6b83b3b3664d2f147cd"
	valkeyPassword = "test-token"
	serviceSecret  = "test-service-secret"
)

// A signed service request is good for one use. Two API replicas that share a Valkey
// refuse its second use wherever it lands, and refuse every signed request while the
// Valkey is down, because neither can tell a first use from a second (#579).
func TestAPIReplicasRefuseAReplayedServiceRequest(t *testing.T) {
	membershipSeed(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	share := t.TempDir()
	valkey := startValkeyWithTLS(t, share)
	replicas := startAPIReplicas(t, 2, newFakeKubernetes(t), share,
		"LOOP_RUNTIME_SERVICE_AUTH_SECRET="+serviceSecret,
		"LOOP_RUNTIME_SERVICE_AUTH_ED25519_PUBLIC_CURRENT="+base64.StdEncoding.EncodeToString(pub),
		"LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_ADDR="+valkey.addr,
		"LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_PASSWORD="+valkeyPassword,
		"LOOP_RUNTIME_SERVICE_AUTH_NONCE_REDIS_CA_FILE="+valkey.caFile,
	)

	signed := signedHeadersFor(t, priv)
	if status, body := serviceRequest(t, replicas[0], signed); status != http.StatusOK {
		t.Fatalf("first use on replica 0: %d %s, want 200", status, body)
	}
	for i, r := range replicas {
		if status, body := serviceRequest(t, r, signed); status != http.StatusUnauthorized {
			t.Errorf("the same request again on replica %d: %d %s, want 401", i, status, body)
		}
	}
	if status, body := serviceRequest(t, replicas[1], signedHeadersFor(t, priv)); status != http.StatusOK {
		t.Errorf("a new request on replica 1: %d %s, want 200", status, body)
	}

	valkey.stop(t)
	for i, r := range replicas {
		status, body := serviceRequest(t, r, signedHeadersFor(t, priv))
		if status != http.StatusServiceUnavailable || !strings.Contains(body, "AUTH_SERVICE_UNAVAILABLE") {
			t.Errorf("a new request on replica %d without the Valkey: %d %s, want 503 AUTH_SERVICE_UNAVAILABLE", i, status, body)
		}
		if got := metricLine(t, r, "loop_runtime_service_auth_nonce_store_errors_total"); got != "1" {
			t.Errorf("replica %d counts %q nonce store errors, want 1", i, got)
		}
	}

	valkey.start(t)
	if status, body := serviceRequest(t, replicas[0], signedHeadersFor(t, priv)); status != http.StatusOK {
		t.Errorf("a new request after the Valkey came back: %d %s, want 200", status, body)
	}
}

// signedHeadersFor signs the request serviceRequest sends, as loop-console would.
func signedHeadersFor(t *testing.T, priv ed25519.PrivateKey) http.Header {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://api/api/v1/projects", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := serviceauth.SignRequestV2(priv, "loop-console", req, membershipOwner, "tn-rls-member-a", time.Now()); err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Service-Auth", serviceSecret)
	req.Header.Set("X-Loop-Runtime-User-ID", membershipOwner)
	req.Header.Set("X-Loop-Runtime-Tenant", "tn-rls-member-a")
	return req.Header
}

func serviceRequest(t *testing.T, r *apiReplica, header http.Header) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, r.url+"/api/v1/projects", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// metricLine is the value of an unlabelled metric on the replica's metrics port.
func metricLine(t *testing.T, r *apiReplica, name string) string {
	t.Helper()
	resp, err := http.Get(r.metricsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(body)) {
		if value, ok := strings.CutPrefix(line, name+" "); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// tlsValkey is a Valkey that speaks TLS only and asks for a password, as ElastiCache with
// in-transit encryption does.
type tlsValkey struct {
	container, addr, caFile string
	client                  *tls.Config
}

func startValkeyWithTLS(t *testing.T, dir string) *tlsValkey {
	t.Helper()
	_ = testPool(t) // no container without the database the test needs
	port := freePort(t)
	v := &tlsValkey{
		container: "api-valkey-" + strings.ToLower(rand.Text()),
		addr:      fmt.Sprintf("127.0.0.1:%d", port),
		caFile:    filepath.Join(dir, "ca.pem"),
	}
	v.client = writeServerCertificate(t, dir)
	// The image's entrypoint drops root to its valkey user (uid 999), which cannot read a key that
	// is 0600 and root's: a test run as root (a heavy-run job) got "Permission denied" on the
	// certificate. valkey-server as the entrypoint runs as --user in every environment.
	out, err := exec.Command("docker", "run", "--detach", "--name", v.container, "--network", "host",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--volume", dir+":/tls:ro",
		"--entrypoint", "valkey-server", valkeyImage, "--port", "0", "--tls-port", fmt.Sprint(port), "--bind", "127.0.0.1", "--save", "",
		"--tls-cert-file", "/tls/server.pem", "--tls-key-file", "/tls/server.key", "--tls-ca-cert-file", "/tls/ca.pem",
		"--tls-auth-clients", "no", "--requirepass", valkeyPassword).CombinedOutput()
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", v.container).Run() })
	if err != nil {
		t.Fatalf("start Valkey: %v\n%s", err, out)
	}
	v.wait(t)
	return v
}

func (v *tlsValkey) wait(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		conn, err := tls.Dial("tcp", v.addr, v.client)
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Valkey does not answer on %s: %v", v.addr, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (v *tlsValkey) stop(t *testing.T) {
	t.Helper()
	if out, err := exec.Command("docker", "stop", "--time", "1", v.container).CombinedOutput(); err != nil {
		t.Fatalf("stop Valkey: %v\n%s", err, out)
	}
}

func (v *tlsValkey) start(t *testing.T) {
	t.Helper()
	if out, err := exec.Command("docker", "start", v.container).CombinedOutput(); err != nil {
		t.Fatalf("start Valkey again: %v\n%s", err, out)
	}
	v.wait(t)
}

// writeServerCertificate writes ca.pem, server.pem and server.key for 127.0.0.1 into dir
// and returns a client configuration that trusts them.
func writeServerCertificate(t *testing.T, dir string) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "valkey"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		IsCA:         true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	for name, content := range map[string][]byte{
		"ca.pem": certificate, "server.pem": certificate,
		"server.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certificate)
	return &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}
