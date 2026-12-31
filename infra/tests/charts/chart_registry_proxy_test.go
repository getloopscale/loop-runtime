// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bufio"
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
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The chart tests download nothing (#2006). `helmfile build` and `template` pull every OCI chart
// a release names, from staging's mirror on GHCR or from the copies there, by tag or by digest.
// helm and helmfile run behind chartRegistryProxy instead: it answers a CONNECT to
// chartRegistryHost from the records `infra/staging/chart-mirror.sh fetch` wrote, under a
// certificate of a CA only this test run trusts (SSL_CERT_FILE), and refuses every other host.
// A record serves the manifest GHCR held and the chart package the lock records, which the fetch
// checked: the manifest's layer is the package's sha256.

// chartRegistryHost is the one registry the helmfiles read OCI charts from in the chart tests.
const chartRegistryHost = "ghcr.io"

// chartRegistryProxy serves a directory of OCI records as chartRegistryHost.
type chartRegistryProxy struct {
	root   string // <root>/<repository>/manifests/<tag or digest>, <root>/blobs/<hex>
	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caPEM  []byte
	leaf   tls.Certificate
	listen net.Listener
}

// newChartRegistryProxy starts the proxy on a loopback port.
func newChartRegistryProxy(root string) (*chartRegistryProxy, error) {
	p := &chartRegistryProxy{root: root}
	if err := p.issue(); err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p.listen = l
	go func() { _ = quietServer(http.HandlerFunc(p.connect)).Serve(l) }()
	return p, nil
}

// issue makes the CA and the certificate for chartRegistryHost it signs.
func (p *chartRegistryProxy) issue() error {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "chart tests registry CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	if p.ca, err = x509.ParseCertificate(caDER); err != nil {
		return err
	}
	p.caKey = caKey
	p.caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: chartRegistryHost},
		DNSNames:     []string{chartRegistryHost},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, p.ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	p.leaf = tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: key}
	return nil
}

// connect accepts a CONNECT to chartRegistryHost:443 and serves the registry over TLS on the
// tunnel. Any other request, or host, is refused: nothing reaches the network.
func (p *chartRegistryProxy) connect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect || r.Host != chartRegistryHost+":443" {
		http.Error(w, fmt.Sprintf("the chart tests reach no network: %s %s is refused", r.Method, r.Host), http.StatusForbidden)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		conn.Close()
		return
	}
	tunnel := tls.Server(&bufferedConn{Conn: conn, r: buf.Reader}, &tls.Config{Certificates: []tls.Certificate{p.leaf}, MinVersion: tls.VersionTLS12})
	_ = quietServer(http.HandlerFunc(p.registry)).Serve(&oneConnListener{conn: tunnel})
}

// registry answers the reads of the OCI distribution API helm makes, from the records.
func (p *chartRegistryProxy) registry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "the chart tests registry is read only", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v2/")
	if path == "" || r.URL.Path == "/v2" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if repo, ref, ok := cutLast(path, "/manifests/"); ok {
		p.manifest(w, r, repo, ref)
		return
	}
	if _, digest, ok := cutLast(path, "/blobs/"); ok {
		p.blob(w, r, digest)
		return
	}
	if repo, ok := strings.CutSuffix(path, "/tags/list"); ok {
		p.tags(w, repo)
		return
	}
	registryError(w, http.StatusNotFound, "NAME_UNKNOWN", "the chart tests registry serves no "+r.URL.Path)
}

func (p *chartRegistryProxy) manifest(w http.ResponseWriter, r *http.Request, repo, ref string) {
	if strings.Contains(repo, "..") || strings.Contains(ref, "/") {
		registryError(w, http.StatusBadRequest, "NAME_INVALID", "bad reference")
		return
	}
	raw, err := os.ReadFile(filepath.Join(p.root, repo, "manifests", ref))
	if err != nil {
		registryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN",
			fmt.Sprintf("%s/%s:%s was not fetched: run infra/staging/chart-mirror.sh fetch, and record it there if a helmfile names it", chartRegistryHost, repo, ref))
		return
	}
	sum := sha256.Sum256(raw)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	var m struct {
		MediaType string `json:"mediaType"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.MediaType == "" {
		m.MediaType = "application/vnd.oci.image.manifest.v1+json"
	}
	w.Header().Set("Content-Type", m.MediaType)
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
	if r.Method == http.MethodGet {
		_, _ = w.Write(raw)
	}
}

func (p *chartRegistryProxy) blob(w http.ResponseWriter, r *http.Request, digest string) {
	hexDigest, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || strings.ContainsAny(hexDigest, "/.") {
		registryError(w, http.StatusBadRequest, "DIGEST_INVALID", "bad digest "+digest)
		return
	}
	raw, err := os.ReadFile(filepath.Join(p.root, "blobs", hexDigest))
	if err != nil {
		registryError(w, http.StatusNotFound, "BLOB_UNKNOWN", "the chart tests registry holds no blob "+digest)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Content-Length", fmt.Sprint(len(raw)))
	if r.Method == http.MethodGet {
		_, _ = w.Write(raw)
	}
}

func (p *chartRegistryProxy) tags(w http.ResponseWriter, repo string) {
	entries, err := os.ReadDir(filepath.Join(p.root, repo, "manifests"))
	if err != nil {
		registryError(w, http.StatusNotFound, "NAME_UNKNOWN", "the chart tests registry holds no "+repo)
		return
	}
	tags := []string{}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "sha256:") {
			tags = append(tags, e.Name())
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": tags})
}

func registryError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": message}}})
}

// quietServer serves h without logging: a client that drops a tunnel is not a failure here, and
// a request the proxy refuses fails the helm command that made it.
func quietServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ErrorLog: log.New(io.Discard, "", 0), ReadHeaderTimeout: time.Minute}
}

// cutLast splits s around the last sep.
func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

// bufferedConn reads first what the CONNECT request's reader already buffered.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// oneConnListener hands http.Serve one connection, then reports itself closed.
type oneConnListener struct {
	mu   sync.Mutex
	conn net.Conn
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil {
		return nil, net.ErrClosed
	}
	c := l.conn
	l.conn = nil
	return c, nil
}

func (l *oneConnListener) Close() error   { return nil }
func (l *oneConnListener) Addr() net.Addr { return &net.TCPAddr{} }

var errNoChartCache = errors.New(chartCacheEnv + " is unset: it names the directory `infra/staging/chart-mirror.sh fetch <dir>` fills, and the chart tests download nothing")

// env is what a helm or helmfile process needs to read charts through the proxy alone: the
// proxy for every scheme, trust in its CA only, and helm homes of the test's own, so no
// repository index or chart comes from a cache this run did not fill.
func (p *chartRegistryProxy) env(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	ca := filepath.Join(home, "ca.pem")
	if err := os.WriteFile(ca, p.caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	proxy := "http://" + p.listen.Addr().String()
	return []string{
		"HTTPS_PROXY=" + proxy, "https_proxy=" + proxy,
		"HTTP_PROXY=" + proxy, "http_proxy=" + proxy,
		"NO_PROXY=", "no_proxy=",
		"SSL_CERT_FILE=" + ca, "SSL_CERT_DIR=" + home,
		"HELM_CACHE_HOME=" + filepath.Join(home, "cache"),
		"HELM_CONFIG_HOME=" + filepath.Join(home, "config"),
		"HELM_DATA_HOME=" + filepath.Join(home, "data"),
		"DOCKER_CONFIG=" + filepath.Join(home, "docker"),
	}
}

// packageProxy is the proxy every helm and helmfile run of this package goes through, over the
// records in the directory chartCacheEnv names.
var packageProxy = sync.OnceValues(func() (*chartRegistryProxy, error) {
	cache := os.Getenv(chartCacheEnv)
	if cache == "" {
		return nil, errNoChartCache
	}
	return newChartRegistryProxy(filepath.Join(cache, "oci"))
})

// chartNetworkEnv is the environment of a helm or helmfile run in the chart tests.
func chartNetworkEnv(t *testing.T) []string {
	t.Helper()
	p, err := packageProxy()
	if err != nil {
		t.Fatal(err)
	}
	return p.env(t)
}

// recordChart writes the OCI record of one chart, as chart-mirror.sh fetch writes it, under
// root: the manifest under the tag and under its digest, the config and the chart layer. It
// returns the manifest digest and the package's sha256.
func recordChart(t *testing.T, root, repo, name, version string) (manifestDigest, packageSum string) {
	t.Helper()
	pkgRoot, sums := fetchedPackage(t, name, version, name)
	layer, err := os.ReadFile(filepath.Join(pkgRoot, name+"-"+version+".tgz"))
	if err != nil {
		t.Fatal(err)
	}
	packageSum = sums[name+" "+version]
	config := []byte(`{"apiVersion":"v2","name":"` + name + `","version":"` + version + `"}`)
	configSum := sha256.Sum256(config)
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.cncf.helm.config.v1+json", "digest": "sha256:" + hex.EncodeToString(configSum[:]), "size": len(config)},
		"layers":        []map[string]any{{"mediaType": "application/vnd.cncf.helm.chart.content.v1.tar+gzip", "digest": "sha256:" + packageSum, "size": len(layer)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifestSum := sha256.Sum256(manifest)
	manifestDigest = "sha256:" + hex.EncodeToString(manifestSum[:])
	for path, body := range map[string][]byte{
		filepath.Join(repo, "manifests", version):                manifest,
		filepath.Join(repo, "manifests", manifestDigest):         manifest,
		filepath.Join("blobs", packageSum):                       layer,
		filepath.Join("blobs", hex.EncodeToString(configSum[:])): config,
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return manifestDigest, packageSum
}

func startedProxy(t *testing.T, root string) *chartRegistryProxy {
	t.Helper()
	p, err := newChartRegistryProxy(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.listen.Close() })
	return p
}

func helmThrough(t *testing.T, p *chartRegistryProxy, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("helm", args...)
	cmd.Env = slices.Concat(os.Environ(), p.env(t))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestTheChartRegistryServesARecordedChartByTagAndByDigest(t *testing.T) {
	root := t.TempDir()
	digest, sum := recordChart(t, root, "getloopscale/charts/some-chart", "some-chart", "1.0.0")
	p := startedProxy(t, root)
	for _, ref := range []string{"oci://ghcr.io/getloopscale/charts/some-chart --version 1.0.0", "oci://ghcr.io/getloopscale/charts/some-chart:1.0.0@" + digest} {
		dest := t.TempDir()
		if out, err := helmThrough(t, p, append(append([]string{"pull"}, strings.Fields(ref)...), "--destination", dest)...); err != nil {
			t.Fatalf("helm pull %s: %v\n%s", ref, err, out)
		}
		pulled, err := filepath.Glob(filepath.Join(dest, "*.tgz"))
		if err != nil || len(pulled) != 1 {
			t.Fatalf("helm pull %s wrote %v (%v)", ref, pulled, err)
		}
		raw, err := os.ReadFile(pulled[0])
		if err != nil {
			t.Fatal(err)
		}
		if got := sha256.Sum256(raw); hex.EncodeToString(got[:]) != sum {
			t.Errorf("helm pull %s got a package other than the recorded one", ref)
		}
	}
}

func TestTheChartRegistryRefusesAReferenceThatWasNotFetched(t *testing.T) {
	root := t.TempDir()
	recordChart(t, root, "getloopscale/charts/some-chart", "some-chart", "1.0.0")
	p := startedProxy(t, root)
	out, err := helmThrough(t, p, "pull", "oci://ghcr.io/getloopscale/charts/some-chart", "--version", "1.0.1", "--destination", t.TempDir())
	if err == nil {
		t.Fatalf("a version that was not fetched was pulled:\n%s", out)
	}
}

// Nothing but the recorded registry answers: a Helm repository, or any other host, is refused.
func TestTheChartRegistryReachesNoOtherHost(t *testing.T) {
	p := startedProxy(t, t.TempDir())
	for _, args := range [][]string{
		{"show", "chart", "metrics-server", "--repo", "https://kubernetes-sigs.github.io/metrics-server"},
		{"show", "chart", "oci://public.ecr.aws/karpenter/karpenter", "--version", "1.15.5"},
		{"show", "chart", "some-chart", "--repo", "http://charts.example.com"},
	} {
		if out, err := helmThrough(t, p, args...); err == nil || !strings.Contains(out, "Forbidden") {
			t.Errorf("helm %s was not refused by the proxy (err %v):\n%s", strings.Join(args, " "), err, out)
		}
	}
}

// Every helmfile the chart tests run goes through the proxy: a chart from any other registry is
// refused, not downloaded.
func TestEveryHelmfileOfTheChartTestsGoesThroughTheProxy(t *testing.T) {
	dir := t.TempDir()
	helmfile := filepath.Join(dir, "helmfile.yaml")
	body := "releases:\n- name: elsewhere\n  namespace: default\n  chart: oci://registry.example.com/charts/elsewhere\n  version: 1.0.0\n"
	if err := os.WriteFile(helmfile, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := helmfileRunResult(t, nil, "-f", helmfile, "template")
	if err == nil || !strings.Contains(stderr, "Forbidden") {
		t.Fatalf("a chart from another registry was not refused by the proxy (err %v):\n%s", err, stderr)
	}
}
