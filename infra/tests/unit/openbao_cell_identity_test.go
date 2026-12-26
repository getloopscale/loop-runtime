// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/infra/tests/testimages"
)

// The cells' delivery identity in OpenBao (getloopscale/loop-runtime#1094), as the openbao-init
// chart provisions it, against a real OpenBao of the version the chart installs. A cell's
// issuer, with a token its own cluster signed, gets a client certificate for its own SPIFFE ID
// and nothing else, in the profile the cell gateway accepts; the core's gateway issuer gets a
// server certificate for the gateway Service and nothing else.

const cellTrustDomain = "staging.getloopscale.com"

type cellIdentityBao struct {
	t      *testing.T
	server string
}

func (b *cellIdentityBao) bao(stdin string, args ...string) (string, error) {
	b.t.Helper()
	cmd := exec.Command("docker", append([]string{"exec", "-i", "-e", "BAO_TOKEN=root", b.server, "bao"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (b *cellIdentityBao) must(stdin string, args ...string) string {
	b.t.Helper()
	out, err := b.bao(stdin, args...)
	if err != nil {
		b.t.Fatalf("bao %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// renderCellIdentityInit renders init.sh of the openbao-init chart with the cell identity on for
// cells and nothing else provisioned, so the script runs against a bare dev server.
func renderCellIdentityInit(t *testing.T, cells ...string) string {
	t.Helper()
	values := filepath.Join(t.TempDir(), "values.yaml")
	content := "secretsEngines: []\nauthMethods: []\npolicies: []\nauthRoles: []\ntransitKeys: []\ndatabaseRoles: []\nkubernetesRoles: []\n" +
		"cellIdentity:\n  enabled: true\n  trustDomain: " + cellTrustDomain + "\n  cells: [" + strings.Join(cells, ", ") + "]\n"
	if err := os.WriteFile(values, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("helm", "template", "t", filepath.Join(repoRoot(), "infra/helm/openbao-init"),
		"-f", values, "--show-only", "templates/configmap.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal(out, &cm); err != nil {
		t.Fatalf("the rendered ConfigMap: %v\n%s", err, out)
	}
	script, ok := cm.Data["init.sh"]
	if !ok {
		t.Fatalf("no init.sh in the rendered ConfigMap:\n%s", out)
	}
	return script
}

func newCellIdentityBao(t *testing.T) *cellIdentityBao {
	t.Helper()
	if err := exec.Command("docker", "info").Run(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("docker does not answer, and CI must run this test: %v", err)
		}
		t.Skip("docker does not answer (https://github.com/getloopscale/loop-runtime/issues/68)")
	}
	b := &cellIdentityBao{t: t, server: fmt.Sprintf("openbao-cell-identity-%d", time.Now().UnixNano())}
	out, err := exec.Command("docker", "run", "-d", "--name", b.server, "-e", "BAO_ADDR=http://127.0.0.1:8200",
		"--entrypoint", "bao", testimages.OpenBao, "server", "-dev", "-dev-root-token-id=root").CombinedOutput()
	if err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", b.server).Run() })
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(time.Second) {
		if _, err := b.bao("", "status"); err == nil {
			return b
		}
		if time.Now().After(deadline) {
			t.Fatalf("OpenBao did not come up: %s", b.must("", "status"))
		}
	}
}

func (b *cellIdentityBao) runInit(script string) {
	b.t.Helper()
	cmd := exec.Command("docker", "exec", "-i", "-e", "BAO_TOKEN=root", b.server, "sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		b.t.Fatalf("init.sh: %v\n%s", err, out)
	}
}

// clusterSigner is a cluster's service account signing key and its issuer.
type clusterSigner struct {
	key    *ecdsa.PrivateKey
	issuer string
}

func newClusterSigner(t *testing.T, issuer string) clusterSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return clusterSigner{key: key, issuer: issuer}
}

// configure writes the keys of signers to the mount, with the issuer of the first, in the form
// infra/staging/cell-identity.sh sends: the PEM blocks joined by commas on stdin. A cluster
// that rotates its signing key publishes two keys at once.
func (b *cellIdentityBao) configure(mount string, signers ...clusterSigner) {
	b.t.Helper()
	var blocks []string
	for _, s := range signers {
		der, err := x509.MarshalPKIXPublicKey(&s.key.PublicKey)
		if err != nil {
			b.t.Fatal(err)
		}
		blocks = append(blocks, strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))))
	}
	b.must(strings.Join(blocks, ","), "write", "auth/"+mount+"/config", "jwt_validation_pubkeys=-", "bound_issuer="+signers[0].issuer)
}

// token is a service account token of the cluster, as kubelet's TokenRequest would give one.
func (s clusterSigner) token(t *testing.T, namespace, account, audience string) string {
	t.Helper()
	enc := base64.RawURLEncoding.EncodeToString
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "typ": "JWT", "kid": "k"})
	now := time.Now()
	claims, _ := json.Marshal(map[string]any{
		"iss": s.issuer, "sub": "system:serviceaccount:" + namespace + ":" + account, "aud": []string{audience},
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
	})
	signed := enc(header) + "." + enc(claims)
	digest := sha256.Sum256([]byte(signed))
	r, sv, err := ecdsa.Sign(rand.Reader, s.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := append(r.FillBytes(make([]byte, 32)), sv.FillBytes(make([]byte, 32))...)
	return signed + "." + enc(sig)
}

// login logs in on the mount's role and returns the client token, or the error OpenBao gave.
func (b *cellIdentityBao) login(mount, role, jwt string) (string, error) {
	b.t.Helper()
	out, err := b.bao(jwt, "write", "-format=json", "auth/"+mount+"/login", "role="+role, "jwt=-")
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, out)
	}
	var resp struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		b.t.Fatalf("login answer: %v\n%s", err, out)
	}
	return resp.Auth.ClientToken, nil
}

// sign asks pki-delivery/sign/<role> to sign a fresh CSR with token, with the API fields
// cert-manager sends (uri_sans, alt_names), and returns the leaf and the issuing CA.
func (b *cellIdentityBao) sign(token, role, field, value string, extra ...string) (*x509.Certificate, string, error) {
	b.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		b.t.Fatal(err)
	}
	tmpl := &x509.CertificateRequest{Subject: pkix.Name{}}
	switch field {
	case "uri_sans":
		u, err := url.Parse(value)
		if err != nil {
			b.t.Fatal(err)
		}
		tmpl.URIs = []*url.URL{u}
	case "alt_names":
		tmpl.DNSNames = []string{value}
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, key)
	if err != nil {
		b.t.Fatal(err)
	}
	csr := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
	args := append([]string{"exec", "-i", "-e", "BAO_TOKEN=" + token, b.server, "bao", "write", "-format=json",
		"pki-delivery/sign/" + role, "csr=-", field + "=" + value}, extra...)
	cmd := exec.Command("docker", args...)
	cmd.Stdin = strings.NewReader(csr)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, "", fmt.Errorf("%v: %s", err, out)
	}
	var resp struct {
		Data struct {
			Certificate string   `json:"certificate"`
			IssuingCA   string   `json:"issuing_ca"`
			CAChain     []string `json:"ca_chain"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		b.t.Fatalf("sign answer: %v\n%s", err, out)
	}
	if n := strings.Count(resp.Data.Certificate, "BEGIN CERTIFICATE"); n != 1 {
		b.t.Fatalf("the signed certificate field holds %d certificates, want the leaf alone", n)
	}
	block, _ := pem.Decode([]byte(resp.Data.Certificate))
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		b.t.Fatal(err)
	}
	return leaf, resp.Data.IssuingCA, nil
}

func TestOpenBaoGivesEachCellAClientCertificateForItsOwnIDOnly(t *testing.T) {
	b := newCellIdentityBao(t)
	script := renderCellIdentityInit(t, "cell-1", "cell-2")
	b.runInit(script)
	ca := b.must("", "read", "-field=certificate", "pki-delivery/cert/ca")
	b.runInit(script) // idempotent: a second run keeps the CA
	if again := b.must("", "read", "-field=certificate", "pki-delivery/cert/ca"); again != ca {
		t.Fatal("a second run of init.sh replaced the CA of pki-delivery")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ca)) {
		t.Fatalf("pki-delivery/cert/ca is not a certificate: %q", ca)
	}

	cell1, cell2 := newClusterSigner(t, "https://cell-1.example"), newClusterSigner(t, "https://cell-2.example")
	// cell-1 is rotating its signing key: both keys are published, and a token of either logs in.
	cell1Next := clusterSigner{key: newClusterSigner(t, "").key, issuer: cell1.issuer}
	b.configure("jwt-cell-1", cell1, cell1Next)
	b.configure("jwt-cell-2", cell2)
	const ns, sa, aud = "loop-runtime-system", "loop-runtime-cell-identity-issuer", "vault://loop-runtime-system/loop-runtime-cell-identity"
	if _, err := b.login("jwt-cell-1", "cell-identity", cell1Next.token(t, ns, sa, aud)); err != nil {
		t.Errorf("a token signed with cell-1's second published key cannot log in: %v", err)
	}

	token, err := b.login("jwt-cell-1", "cell-identity", cell1.token(t, ns, sa, aud))
	if err != nil {
		t.Fatalf("cell-1's issuer cannot log in: %v", err)
	}
	id := "spiffe://" + cellTrustDomain + "/cell/cell-1"
	leaf, issuing, err := b.sign(token, "cell-1", "uri_sans", id)
	if err != nil {
		t.Fatalf("cell-1's issuer cannot get cell-1's certificate: %v", err)
	}
	if strings.TrimSpace(issuing) != strings.TrimSpace(ca) {
		t.Error("the issuing CA is not pki-delivery's CA, which the gateway trusts and the agent gets as ca.crt")
	}
	// The cell gateway's profile (api/internal/cellgateway/identity.go).
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != id {
		t.Errorf("URI SANs %v, want exactly %s", leaf.URIs, id)
	}
	if len(leaf.DNSNames)+len(leaf.IPAddresses)+len(leaf.EmailAddresses) != 0 {
		t.Errorf("other SANs: %v %v %v", leaf.DNSNames, leaf.IPAddresses, leaf.EmailAddresses)
	}
	if !slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) {
		t.Errorf("extended key usages %v, want clientAuth alone", leaf.ExtKeyUsage)
	}
	if leaf.IsCA || leaf.KeyUsage&(x509.KeyUsageCertSign|x509.KeyUsageCRLSign) != 0 {
		t.Error("the leaf can act as a CA")
	}
	if life := leaf.NotAfter.Sub(leaf.NotBefore); life > 25*time.Hour {
		t.Errorf("the leaf lives %s, want at most a day", life)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("the leaf does not chain directly to pki-delivery's CA: %v", err)
	}

	// A certificate that outlives the day the role allows would outlive the cell's access too:
	// nothing revokes it (no_store).
	for _, ask := range []string{"not_after=2034-01-01T00:00:00Z", "ttl=8760h"} {
		if leaf, _, err := b.sign(token, "cell-1", "uri_sans", id, ask); err == nil && leaf.NotAfter.Sub(leaf.NotBefore) > 25*time.Hour {
			t.Errorf("asking %s gives a certificate valid until %s", ask, leaf.NotAfter)
		}
	}

	// The same token asks for another cell: refused by the role and by the policy.
	if _, _, err := b.sign(token, "cell-1", "uri_sans", "spiffe://"+cellTrustDomain+"/cell/cell-2"); err == nil {
		t.Error("cell-1's role signed a certificate for cell-2")
	}
	if _, _, err := b.sign(token, "cell-2", "uri_sans", "spiffe://"+cellTrustDomain+"/cell/cell-2"); err == nil {
		t.Error("cell-1's token signed on cell-2's role")
	}
	if _, _, err := b.sign(token, "cell-gateway", "alt_names", "loop-runtime-cell-gateway.loop-runtime-system.svc"); err == nil {
		t.Error("cell-1's token signed a gateway certificate")
	}

	// Tokens that are not cell-1's issuer's are refused at login.
	for name, jwt := range map[string]string{
		"another service account":       cell1.token(t, ns, "loop-runtime-delivery-agent", aud),
		"another namespace":             cell1.token(t, "default", sa, aud),
		"another audience":              cell1.token(t, ns, sa, "vault://loop-runtime-system/other"),
		"signed by cell-2":              cell2.token(t, ns, sa, aud),
		"cell-1's key, cell-2's issuer": clusterSigner{key: cell1.key, issuer: cell2.issuer}.token(t, ns, sa, aud),
	} {
		if _, err := b.login("jwt-cell-1", "cell-identity", jwt); err == nil {
			t.Errorf("%s: logged in on jwt-cell-1", name)
		}
	}
}

func TestOpenBaoGivesTheGatewayIssuerAServerCertificateForTheGatewayServiceOnly(t *testing.T) {
	b := newCellIdentityBao(t)
	b.runInit(renderCellIdentityInit(t, "cell-1"))
	core := newClusterSigner(t, "https://core.example")
	b.configure("jwt-core", core)
	token, err := b.login("jwt-core", "cell-gateway",
		core.token(t, "loop-runtime-system", "loop-runtime-cell-gateway-issuer", "vault://loop-runtime-system/loop-runtime-cell-gateway"))
	if err != nil {
		t.Fatalf("the gateway issuer cannot log in: %v", err)
	}
	for _, name := range []string{"loop-runtime-cell-gateway.loop-runtime-system.svc", "loop-runtime-cell-gateway.loop-runtime-system.svc.cluster.local"} {
		leaf, _, err := b.sign(token, "cell-gateway", "alt_names", name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) || len(leaf.URIs) != 0 || leaf.IsCA {
			t.Errorf("%s: EKU %v, URIs %v, CA %v; want serverAuth alone, no URI, not a CA", name, leaf.ExtKeyUsage, leaf.URIs, leaf.IsCA)
		}
	}
	if leaf, _, err := b.sign(token, "cell-gateway", "alt_names", "loop-runtime-cell-gateway.loop-runtime-system.svc",
		"not_after=2034-01-01T00:00:00Z"); err == nil && leaf.NotAfter.Sub(leaf.NotBefore) > 25*time.Hour {
		t.Errorf("the gateway role gives a certificate valid until %s", leaf.NotAfter)
	}
	if _, _, err := b.sign(token, "cell-gateway", "alt_names", "api.staging.getloopscale.com"); err == nil {
		t.Error("the gateway role signed a name that is not the gateway Service's")
	}
	if _, _, err := b.sign(token, "cell-1", "uri_sans", "spiffe://"+cellTrustDomain+"/cell/cell-1"); err == nil {
		t.Error("the gateway issuer's token signed a cell certificate")
	}
	if _, err := b.login("jwt-core", "cell-gateway",
		core.token(t, "loop-runtime-system", "loop-runtime-api", "vault://loop-runtime-system/loop-runtime-cell-gateway")); err == nil {
		t.Error("another core service account logged in as the gateway issuer")
	}
}

// A cell named cell-gateway would rewrite the gateway's server role as a client role.
func TestTheCellIdentityRefusesACellNamedLikeTheGatewayRole(t *testing.T) {
	out, err := exec.Command("helm", "template", "t", filepath.Join(repoRoot(), "infra/helm/openbao-init"),
		"--set", "cellIdentity.enabled=true", "--set", "cellIdentity.trustDomain="+cellTrustDomain,
		"--set", "cellIdentity.cells={cell-1,cell-gateway}").CombinedOutput()
	if err == nil {
		t.Fatalf("the chart renders a cell named cell-gateway:\n%s", out)
	}
	if !strings.Contains(string(out), "cell-gateway") {
		t.Errorf("the refusal does not name the cell:\n%s", out)
	}
}
