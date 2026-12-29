// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/infra/tests/testimages"
)

// The staging edge serves a tenant's custom domain while the API is down (#1632): the edge
// resolver beside Caddy answers which cell serves the host from the routes store, for the
// certificate and for every request, and the API is on neither path.
//
// The test runs the repository's Caddyfile with the Caddy binary the staging host installs
// (taskfiles/staging.yml pins its version and checksum) and the edge resolver built from
// api/cmd/edge-resolver, in one container network as on the host. Beside them, in this
// process: the AWS emulator's endpoint, which answers 503 for the core ALB, where the API
// is, and names the cell for the cell's ALB; and the routes store, a CloudFront
// KeyValueStore that holds one active custom domain.
//
// One change is made to the Caddyfile: Caddy's own CA issues the on-demand certificates in
// place of Let's Encrypt, which a test cannot reach. Caddy still asks the ask site before it
// issues one, which is what the test proves.
func TestTheStagingEdgeServesACustomDomainWhileTheAPIIsDown(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker is required to run the staging edge: %v", err)
	}
	if out, err := exec.Command("docker", "pull", "-q", testimages.Alpine).CombinedOutput(); err != nil {
		t.Fatalf("docker pull %s: %v\n%s", testimages.Alpine, err, out)
	}
	dir := t.TempDir()
	caddy := stagingCaddyBinary(t, dir)
	resolver := buildEdgeResolver(t, dir)

	const (
		coreALB    = "core-alb.emulator.test"
		cellALB    = "cell-1-alb.emulator.test"
		activeHost = "shop.customer.test"
		absentHost = "new.customer.test"
		kvsARN     = "arn:aws:cloudfront::123456789012:key-value-store/app-routes"
	)
	ca := newEdgeTestCA(t)
	originCert := ca.issue(t, "host.docker.internal")
	appsCert := ca.issue(t, "*.apps.content.test")
	writeEdgeFile(t, filepath.Join(dir, "origin-ca.pem"), ca.certPEM)
	writeEdgeFile(t, filepath.Join(dir, "credentials", "apps.crt"), appsCert.certPEM)
	writeEdgeFile(t, filepath.Join(dir, "credentials", "apps.key"), appsCert.keyPEM)
	writeEdgeFile(t, filepath.Join(dir, "cell-origins"), []byte("cell-1 "+cellALB+"\n"))

	// The emulator's endpoint: every ALB on one address, told apart by Host.
	originTLS, err := tls.X509KeyPair(originCert.certPEM, originCert.keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	var apiAsked sync.Map
	origin := serveForContainers(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Host {
		case coreALB:
			apiAsked.Store(r.URL.Path, true)
			http.Error(w, "the API is down", http.StatusServiceUnavailable)
		case cellALB:
			if r.Header.Get("X-Loop-Runtime-Cell") != "" {
				http.Error(w, "the edge passed its own routing header on", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, "cell-1 serves %s", r.Header.Get("X-Forwarded-Host"))
		default:
			http.Error(w, "no load balancer is named "+r.Host, http.StatusMisdirectedRequest)
		}
	}), &tls.Config{Certificates: []tls.Certificate{originTLS}})

	// The routes store, as the API's edge publisher writes it.
	store := serveForContainers(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/keys") {
			http.Error(w, "this store answers ListKeys only: "+r.Method+" "+r.URL.Path, http.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]string{
			{"Key": "route:" + activeHost, "Value": `{"cellId":"cell-1"}`},
			{"Key": "origin:cell-1", "Value": `{"domain":"` + cellALB + `"}`},
		}})
	}), nil)

	caddyfile := testCaddyfile(t, stagingCaddyfile(t))
	writeEdgeFile(t, filepath.Join(dir, "Caddyfile"), []byte(caddyfile))
	writeEdgeFile(t, filepath.Join(dir, "caddy"), caddy)
	writeEdgeFile(t, filepath.Join(dir, "edge-resolver"), resolver)
	for _, bin := range []string{"caddy", "edge-resolver"} {
		if err := os.Chmod(filepath.Join(dir, bin), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const askPort, resolverPort = "9180", "9181"
	edgeEnv := map[string]string{
		"EDGE_BIND_ADDRESS":       "0.0.0.0",
		"EDGE_HOSTS":              "console.platform.test",
		"EDGE_ALB_DNS_NAME":       coreALB,
		"EDGE_ORIGIN":             "https://host.docker.internal:" + origin.port,
		"EDGE_ORIGIN_CA":          "/edge/origin-ca.pem",
		"EDGE_APPS_DOMAIN":        "apps.content.test",
		"EDGE_PLATFORM_DOMAIN":    "platform.test",
		"EDGE_CONTENT_DOMAIN":     "content.test",
		"EDGE_ASK_PORT":           askPort,
		"EDGE_RESOLVER_PORT":      resolverPort,
		"EDGE_CELL_ORIGINS":       "/edge/cell-origins",
		"EDGE_S3_HOST":            "s3.content.test",
		"EDGE_S3_BUCKET":          "workspace-files",
		"EDGE_S3_ARCHIVES_BUCKET": "skill-archives",
		"EDGE_S3_CORS_ORIGIN":     "https://console.platform.test",
		"EDGE_S3_MAX_BODY":        "1MiB",
		"CREDENTIALS_DIRECTORY":   "/edge/credentials",
	}
	// The containers reach this process at the docker host's gateway. A test that itself runs
	// in a container names its own address in EDGE_TEST_PROCESS_ADDRESS instead.
	processAddress := os.Getenv("EDGE_TEST_PROCESS_ADDRESS")
	if processAddress == "" {
		processAddress = "host-gateway"
	}
	// The KeyValueStore client puts the store's account in front of the endpoint's host.
	caddyArgs := []string{"run", "-d", "--add-host", "host.docker.internal:" + processAddress,
		"--add-host", "123456789012.host.docker.internal:" + processAddress,
		"-v", dir + ":/edge:ro"}
	for k, v := range edgeEnv {
		caddyArgs = append(caddyArgs, "-e", k+"="+v)
	}
	caddyArgs = append(caddyArgs, testimages.Alpine, "/edge/caddy", "run", "--config", "/edge/Caddyfile", "--adapter", "caddyfile")
	caddyContainer := edgeContainer(t, caddyArgs...)

	resolverContainer := edgeContainer(t, "run", "-d", "--network", "container:"+caddyContainer, "-v", dir+":/edge:ro",
		"-e", "EDGE_RESOLVER_KVS_ARN="+kvsARN,
		"-e", "EDGE_RESOLVER_LISTEN=127.0.0.1:"+resolverPort,
		"-e", "EDGE_RESOLVER_METRICS_LISTEN=127.0.0.1:9182",
		"-e", "EDGE_RESOLVER_INTERVAL=1s",
		"-e", "EDGE_RESOLVER_MAX_AGE=1m",
		"-e", "AWS_ENDPOINT_URL=http://host.docker.internal:"+store.port,
		"-e", "AWS_REGION=us-east-1",
		"-e", "AWS_ACCESS_KEY_ID=edge-test",
		"-e", "AWS_SECRET_ACCESS_KEY=edge-test",
		testimages.Alpine, "/edge/edge-resolver")

	// The edge is asked at its container's address, which a Linux docker host routes to.
	out, err := exec.Command("docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", caddyContainer).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("docker inspect: %v: %s", err, out)
	}
	edge := net.JoinHostPort(strings.Fields(string(out))[0], "443")

	get := func(host string) (int, string, error) {
		client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			// The certificate is Caddy's own CA's; what matters is that Caddy issued one.
			TLSClientConfig: &tls.Config{ServerName: host, InsecureSkipVerify: true}, //nolint:gosec // see above
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, edge)
			},
		}}
		resp, err := client.Get("https://" + host + "/")
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body), nil
	}

	var code int
	var body string
	deadline := time.Now().Add(60 * time.Second)
	for {
		code, body, err = get(activeHost)
		if err == nil && code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("with the API down, https://%s/ answered %d %q (%v), want 200 from cell-1\ncaddy:\n%s\nresolver:\n%s\nthe API was asked for: %v",
				activeHost, code, body, err, edgeContainerLogs(caddyContainer), edgeContainerLogs(resolverContainer), askedPaths(&apiAsked))
		}
		time.Sleep(time.Second)
	}
	if want := "cell-1 serves " + activeHost; body != want {
		t.Fatalf("https://%s/ answered %q, want %q", activeHost, body, want)
	}

	// A domain the store does not hold, one still provisioning, gets no certificate.
	if code, body, err := get(absentHost); err == nil {
		t.Errorf("https://%s/ answered %d %q, want no certificate for a host the store does not hold", absentHost, code, body)
	}
	if _, asked := apiAsked.Load("/internal/edge/route"); asked {
		t.Error("the edge asked the API's route lookup; the resolver should answer it")
	}
}

// testCaddyfile is the staging Caddyfile with Caddy's own CA in place of Let's Encrypt.
func testCaddyfile(t *testing.T, caddyfile string) string {
	t.Helper()
	global := regexp.MustCompile(`(?m)^\{\n\tdefault_bind \{\$EDGE_BIND_ADDRESS\}\n`)
	if n := len(global.FindAllStringIndex(caddyfile, -1)); n != 1 {
		t.Fatalf("the Caddyfile's global options start %d times with default_bind, want once", n)
	}
	return global.ReplaceAllLiteralString(caddyfile, "{\n\tdefault_bind {$EDGE_BIND_ADDRESS}\n\tlocal_certs\n\tskip_install_trust\n")
}

// stagingCaddyBinary downloads the Caddy release the staging host installs and checks it
// against the checksum the task pins.
func stagingCaddyBinary(t *testing.T, dir string) []byte {
	t.Helper()
	task, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles/staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`(?m)^\s*CADDY_VERSION: (v[0-9.]+)$`).FindSubmatch(task)
	sum := regexp.MustCompile(`(?m)^\s*CADDY_SHA256: ([0-9a-f]{64})$`).FindSubmatch(task)
	if version == nil || sum == nil {
		t.Fatal("taskfiles/staging.yml pins no CADDY_VERSION and CADDY_SHA256")
	}
	if runtime.GOARCH != "amd64" {
		t.Fatalf("the staging host's Caddy is the linux_amd64 release, and this machine is %s", runtime.GOARCH)
	}
	v := string(version[1])
	url := fmt.Sprintf("https://github.com/caddyserver/caddy/releases/download/%s/caddy_%s_linux_amd64.tar.gz", v, strings.TrimPrefix(v, "v"))
	resp, err := http.Get(url) //nolint:gosec,noctx // a pinned release, checked below
	if err != nil {
		t.Fatalf("download %s: %v", url, err)
	}
	defer resp.Body.Close()
	archive, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("download %s: HTTP %d: %v", url, resp.StatusCode, err)
	}
	got := sha256.Sum256(archive)
	if hex.EncodeToString(got[:]) != string(sum[1]) {
		t.Fatalf("%s has SHA-256 %x, and taskfiles/staging.yml pins %s", url, got, sum[1])
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			t.Fatalf("no caddy in %s: %v", url, err)
		}
		if h.Name == "caddy" {
			bin, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			return bin
		}
	}
}

// buildEdgeResolver builds api/cmd/edge-resolver for the container.
func buildEdgeResolver(t *testing.T, dir string) []byte {
	t.Helper()
	out := filepath.Join(dir, "build", "edge-resolver")
	cmd := exec.Command("go", "build", "-o", out, "./cmd/edge-resolver")
	cmd.Dir = filepath.Join(repoRoot(), "api")
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the edge resolver: %v\n%s", err, msg)
	}
	bin, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

type edgeListener struct{ port string }

// serveForContainers serves h where a container reaches it through host-gateway, over TLS
// when cfg is set.
func serveForContainers(t *testing.T, h http.Handler, cfg *tls.Config) edgeListener {
	t.Helper()
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	if cfg != nil {
		l = tls.NewListener(l, cfg)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return edgeListener{port: port}
}

// edgeContainer starts a container and removes it when the test ends.
func edgeContainer(t *testing.T, args ...string) string {
	t.Helper()
	var stderr bytes.Buffer
	cmd := exec.Command("docker", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args[:2], " "), err, stderr.String())
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
	return id
}

func edgeContainerLogs(id string) string {
	out, _ := exec.Command("docker", "logs", "--tail", "60", id).CombinedOutput()
	return string(out)
}

func askedPaths(m *sync.Map) []string {
	var out []string
	m.Range(func(k, _ any) bool { out = append(out, fmt.Sprint(k)); return true })
	return out
}

func writeEdgeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

type edgeTestCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
}

type edgeIssued struct{ certPEM, keyPEM []byte }

func newEdgeTestCA(t *testing.T) edgeTestCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "edge test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return edgeTestCA{cert: cert, key: key, certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca edgeTestCA) issue(t *testing.T, name string) edgeIssued {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return edgeIssued{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}
