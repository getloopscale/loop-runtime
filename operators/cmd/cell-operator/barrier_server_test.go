// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrierserver"
)

// writeKeyPair writes a self-signed serving key pair for 127.0.0.1 into dir as the kubelet
// mounts a Secret: the files are links through ..data to a directory of their own, and a new
// key pair replaces ..data in one rename. It returns the certificate.
func writeKeyPair(t *testing.T, dir string, serial int64) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "barrier"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	version := fmt.Sprintf("..%d", serial)
	if err := os.Mkdir(filepath.Join(dir, version), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, block := range map[string]*pem.Block{certFileName: {Type: "CERTIFICATE", Bytes: der}, keyFileName: {Type: "EC PRIVATE KEY", Bytes: keyDER}} {
		if err := os.WriteFile(filepath.Join(dir, version, name), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, name)
		if _, err := os.Lstat(link); os.IsNotExist(err) {
			if err := os.Symlink(filepath.Join("..data", name), link); err != nil {
				t.Fatal(err)
			}
		}
	}
	tmp := filepath.Join(dir, "..data_tmp")
	if err := os.Symlink(version, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// fakeAPIServer serves discovery and one namespace, without the cleanup label.
func fakeAPIServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var v any
		switch r.URL.Path {
		case "/api":
			v = metav1.APIVersions{TypeMeta: metav1.TypeMeta{Kind: "APIVersions"}, Versions: []string{"v1"}}
		case "/apis":
			v = metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"}}
		case "/api/v1":
			v = metav1.APIResourceList{TypeMeta: metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"}, GroupVersion: "v1",
				APIResources: []metav1.APIResource{{Name: "namespaces", Kind: "Namespace", Verbs: []string{"get"}}}}
		case "/api/v1/namespaces/shop-production":
			v = corev1.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: metav1.ObjectMeta{Name: "shop-production"}}
		default:
			http.Error(w, "not served", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(v)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// liveClient is a client of fakeAPIServer.
func liveClient(t *testing.T) client.Client {
	t.Helper()
	c, err := barrierserver.NewLiveClient(&rest.Config{Host: fakeAPIServer(t).URL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func freeAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// barrierServer is a barrier server run by a test, on its own ports and key pair directory.
type barrierServer struct {
	cfg    config
	cancel context.CancelFunc
	done   chan error
}

func startBarrierServer(t *testing.T, dir string) *barrierServer {
	t.Helper()
	api := fakeAPIServer(t)
	cfg, err := loadConfig([]string{"--controller=barrier-server", "--operator=system:serviceaccount:loop-runtime-system:op",
		"--tls-dir=" + dir, "--webhook-bind-address=" + freeAddress(t), "--health-probe-bind-address=" + freeAddress(t)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &barrierServer{cfg: cfg, cancel: cancel, done: make(chan error, 1)}
	go func() { s.done <- runBarrierServer(ctx, cfg, &rest.Config{Host: api.URL}) }()
	t.Cleanup(cancel)
	// Ready is the barrier the test waits on: the server says when it serves.
	plain := &http.Client{Timeout: 10 * time.Second}
	waitUntil(t, "the server to be ready", func() bool {
		select {
		case err := <-s.done:
			t.Fatalf("the server stopped before it was ready: %v", err)
		default:
		}
		resp, err := plain.Get("http://" + cfg.healthProbeAddr + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	return s
}

// stop ends the server's context and returns what the server returned.
func (s *barrierServer) stop(t *testing.T) error {
	t.Helper()
	s.cancel()
	select {
	case err := <-s.done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the server did not stop within 30s of its context ending")
		return nil
	}
}

// waitUntil polls cond until it holds, for at most 30 seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func tlsClientFor(cert *x509.Certificate) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, DisableKeepAlives: true}}
}

func cleanupReview(t *testing.T) []byte {
	t.Helper()
	req := &admissionv1.AdmissionRequest{UID: "write", Operation: admissionv1.Create, Namespace: "shop-production", Name: "late",
		Resource: metav1.GroupVersionResource{Version: "v1", Resource: "configmaps"},
		UserInfo: authenticationv1.UserInfo{Username: "system:serviceaccount:shop:app"}}
	body, err := json.Marshal(admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: req})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func admitted(t *testing.T, resp *http.Response, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("POST the review over TLS: %v", err)
	}
	defer resp.Body.Close()
	var out admissionv1.AdmissionReview
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK || out.Response == nil || out.Response.UID != "write" || !out.Response.Allowed {
		t.Fatalf("the review's answer: HTTP %d, %v, %+v", resp.StatusCode, err, out.Response)
	}
}

// The barrier server answers an AdmissionReview over TLS with the key pair of its directory,
// and stops when its context ends.
func TestBarrierServerAnswersReviewsOverTLS(t *testing.T) {
	dir := t.TempDir()
	cert := writeKeyPair(t, dir, 1)
	s := startBarrierServer(t, dir)
	resp, err := tlsClientFor(cert).Post("https://"+s.cfg.webhookAddr+barrierserver.CleanupPath, "application/json", bytes.NewReader(cleanupReview(t)))
	admitted(t, resp, err)
	if err := s.stop(t); err != nil {
		t.Fatalf("the server stopped with %v", err)
	}
}

// A key pair cert-manager renews reaches the server without a restart (#1296): once the
// kubelet swaps the Secret's files, a new handshake presents the new certificate.
func TestBarrierServerServesARenewedKeyPair(t *testing.T) {
	dir := t.TempDir()
	writeKeyPair(t, dir, 1)
	s := startBarrierServer(t, dir)
	renewed := writeKeyPair(t, dir, 2)
	presented := func() *x509.Certificate {
		conn, err := tls.Dial("tcp", s.cfg.webhookAddr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}) //nolint:gosec // G402: the test reads which certificate is presented
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		defer conn.Close()
		return conn.ConnectionState().PeerCertificates[0]
	}
	waitUntil(t, "the server to present the renewed certificate", func() bool { return presented().SerialNumber.Cmp(renewed.SerialNumber) == 0 })
	resp, err := tlsClientFor(renewed).Post("https://"+s.cfg.webhookAddr+barrierserver.CleanupPath, "application/json", bytes.NewReader(cleanupReview(t)))
	admitted(t, resp, err)
}

// HTTP/2 frame types and the ACK flag of SETTINGS (RFC 9113, section 6).
const (
	h2Settings byte = 0x4
	h2GoAway   byte = 0x7
	h2Ack      byte = 0x1
)

// h2Frame is an HTTP/2 frame with no payload, on stream 0.
func h2Frame(kind, flags byte) []byte { return []byte{0, 0, 0, kind, flags, 0, 0, 0, 0} }

// awaitGoAway opens an HTTP/2 connection to the webhook port, leaves it idle, and returns a
// channel that gets nil when the server sends GOAWAY on it, or the error that ended it first.
// GOAWAY is the one sign of Shutdown a client sees before the requests in flight end: ServeTLS
// hooks the graceful shutdown of HTTP/2 into Shutdown (RegisterOnShutdown), which runs it once
// its listeners are closed and then only waits for the connections to finish. Close runs no
// hook: it cuts every connection, this one with no GOAWAY.
func awaitGoAway(t *testing.T, addr string, cert *x509.Certificate) <-chan error {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatalf("open an HTTP/2 connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if p := conn.ConnectionState().NegotiatedProtocol; p != "h2" {
		t.Fatalf("the server negotiated %q, want h2", p)
	}
	if _, err := conn.Write(append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), h2Frame(h2Settings, 0)...)); err != nil {
		t.Fatalf("send the HTTP/2 preface: %v", err)
	}
	// next reads one frame and acknowledges a SETTINGS frame, as a client must.
	next := func() (byte, error) {
		var head [9]byte
		if _, err := io.ReadFull(conn, head[:]); err != nil {
			return 0, err
		}
		length := int64(head[0])<<16 | int64(head[1])<<8 | int64(head[2])
		if _, err := io.CopyN(io.Discard, conn, length); err != nil {
			return 0, err
		}
		if head[3] == h2Settings && head[4]&h2Ack == 0 {
			if _, err := conn.Write(h2Frame(h2Settings, h2Ack)); err != nil {
				return 0, err
			}
		}
		return head[3], nil
	}
	// The server's SETTINGS come first, once it serves the connection: from then on its
	// shutdown reaches this connection.
	if kind, err := next(); err != nil || kind != h2Settings {
		t.Fatalf("the server's first HTTP/2 frame: type %#x, %v; want SETTINGS", kind, err)
	}
	goAway := make(chan error, 1)
	go func() {
		for {
			kind, err := next()
			if err != nil {
				goAway <- fmt.Errorf("the connection ended with no GOAWAY: %w", err)
				return
			}
			if kind == h2GoAway {
				// A client with no stream open closes the connection on GOAWAY; the server
				// would wait a second for it otherwise.
				_ = conn.Close()
				goAway <- nil
				return
			}
		}
	}()
	return goAway
}

// A review in flight when the server is told to stop is answered (#1296): the server drains
// its requests before it returns, and the API server's call does not fail closed. The rest of
// the review is sent only once the server has sent GOAWAY, so it reaches a server that is past
// the point where it would have cut the request.
func TestBarrierServerAnswersTheReviewInFlightWhenItStops(t *testing.T) {
	dir := t.TempDir()
	cert := writeKeyPair(t, dir, 1)
	s := startBarrierServer(t, dir)
	goAway := awaitGoAway(t, s.cfg.webhookAddr, cert)
	body := cleanupReview(t)
	pr, pw := io.Pipe()
	answer := make(chan struct{})
	var resp *http.Response
	var postErr error
	go func() {
		defer close(answer)
		req, err := http.NewRequest(http.MethodPost, "https://"+s.cfg.webhookAddr+barrierserver.CleanupPath, pr)
		if err != nil {
			postErr = err
			return
		}
		req.ContentLength = int64(len(body))
		// The client sends the body only once the server answers 100 Continue, which it does
		// when the handler starts reading: the write below returns once the request is in the
		// handler.
		req.Header.Set("Expect", "100-continue")
		c := tlsClientFor(cert)
		c.Transport.(*http.Transport).ExpectContinueTimeout = 30 * time.Second
		resp, postErr = c.Do(req)
	}()
	// Half the review is in the handler: the server holds the request open, reading the rest.
	if _, err := pw.Write(body[:len(body)/2]); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- s.stop(t) }()
	select {
	case err := <-goAway:
		if err != nil {
			t.Fatalf("the server stopped without draining its connections: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the server sent no GOAWAY within 30s of being told to stop")
	}
	// The server is not ready once it is told to stop; the request is still in flight.
	r, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + s.cfg.healthProbeAddr + "/readyz")
	if err != nil {
		t.Fatalf("the health server stopped while a review was in flight: %v", err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/readyz answered HTTP %d while the server stops, want %d", r.StatusCode, http.StatusServiceUnavailable)
	}
	if _, err := pw.Write(body[len(body)/2:]); err != nil {
		<-answer
		t.Fatalf("the server cut the review in flight: %v (the rest of its body: %v)", postErr, err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	<-answer
	admitted(t, resp, postErr)
	if err := <-stopped; err != nil {
		t.Fatalf("the server stopped with %v", err)
	}
}
