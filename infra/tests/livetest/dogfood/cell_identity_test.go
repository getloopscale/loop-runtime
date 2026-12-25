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
	"fmt"
	"math/big"
	"net"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "pki-delivery"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCA{cert, key}
}

func (ca testCA) issue(t *testing.T, serial int64, tmpl *x509.Certificate) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl.SerialNumber = big.NewInt(serial)
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return cert, key
}

func cellLeaf(t *testing.T, ca testCA, uris ...string) *x509.Certificate {
	tmpl := &x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	for _, u := range uris {
		parsed, err := url.Parse(u)
		if err != nil {
			t.Fatal(err)
		}
		tmpl.URIs = append(tmpl.URIs, parsed)
	}
	cert, _ := ca.issue(t, 0x1A2B, tmpl)
	return cert
}

func TestCheckCellCertificate_AcceptsTheCellsIDAloneFromTheCA(t *testing.T) {
	ca := newTestCA(t)
	leaf := cellLeaf(t, ca, "spiffe://staging.example/cell/cell-1")
	if err := CheckCellCertificate(leaf, []*x509.Certificate{ca.cert}, "staging.example", "cell-1"); err != nil {
		t.Fatalf("CheckCellCertificate: %v", err)
	}
}

func TestCheckCellCertificate_RefusesWhatTheGatewayWouldRefuse(t *testing.T) {
	ca, other := newTestCA(t), newTestCA(t)
	server, _ := ca.issue(t, 7, &x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		URIs: []*url.URL{{Scheme: "spiffe", Host: "staging.example", Path: "/cell/cell-1"}}})
	withDNS, _ := ca.issue(t, 8, &x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs: []*url.URL{{Scheme: "spiffe", Host: "staging.example", Path: "/cell/cell-1"}}, DNSNames: []string{"cell-1.example"}})
	for name, c := range map[string]struct {
		leaf *x509.Certificate
		cas  []*x509.Certificate
	}{
		"another cell":        {cellLeaf(t, ca, "spiffe://staging.example/cell/cell-0"), []*x509.Certificate{ca.cert}},
		"another domain":      {cellLeaf(t, ca, "spiffe://other.example/cell/cell-1"), []*x509.Certificate{ca.cert}},
		"two IDs":             {cellLeaf(t, ca, "spiffe://staging.example/cell/cell-1", "spiffe://staging.example/cell/cell-0"), []*x509.Certificate{ca.cert}},
		"a server cert":       {server, []*x509.Certificate{ca.cert}},
		"a DNS name":          {withDNS, []*x509.Certificate{ca.cert}},
		"another CA":          {cellLeaf(t, ca, "spiffe://staging.example/cell/cell-1"), []*x509.Certificate{other.cert}},
		"no CA in the Secret": {cellLeaf(t, ca, "spiffe://staging.example/cell/cell-1"), nil},
	} {
		if err := CheckCellCertificate(c.leaf, c.cas, "staging.example", "cell-1"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func pemOf(certs ...*x509.Certificate) string {
	var b strings.Builder
	for _, c := range certs {
		_ = pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	}
	return b.String()
}

// The Secret is read field by field: the journey never asks for tls.key.
func TestReadCertificateSecret_ReadsTheCertificateAndCAButNeverTheKey(t *testing.T) {
	ca := newTestCA(t)
	leaf := cellLeaf(t, ca, "spiffe://staging.example/cell/cell-1")
	var asked []string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		asked = append(asked, joined)
		switch {
		case strings.Contains(joined, `tls\.crt`):
			return base64.StdEncoding.EncodeToString([]byte(pemOf(leaf))), nil
		case strings.Contains(joined, `ca\.crt`):
			return base64.StdEncoding.EncodeToString([]byte(pemOf(ca.cert))), nil
		}
		return "", nil
	}
	got, cas, err := ReadCertificateSecret(context.Background(), kubectl, "cell-1", "loop-runtime-system", "creds")
	if err != nil {
		t.Fatalf("ReadCertificateSecret: %v", err)
	}
	if got.SerialNumber.Cmp(leaf.SerialNumber) != 0 || len(cas) != 1 || !cas[0].Equal(ca.cert) {
		t.Errorf("read %v and %d CAs", got.SerialNumber, len(cas))
	}
	for _, a := range asked {
		fields := strings.Fields(a)
		if strings.Contains(a, "tls.key") || strings.Contains(a, `tls\.key`) || slices.Contains(fields, "yaml") || slices.Contains(fields, "json") || !strings.Contains(a, "jsonpath={.data.") {
			t.Errorf("asked for more than the certificates: %s", a)
		}
	}
}

func TestGatewayConnections_ReadsTheCellsAndSerialsOfTheAPIsLog(t *testing.T) {
	logs := strings.Join([]string{
		`{"time":"2026-12-25T21:00:00Z","level":"INFO","msg":"request","path":"/api/v1/health"}`,
		`{"time":"2026-12-25T21:01:00.5Z","level":"INFO","msg":"cell gateway: cell connected","cell_id":"cell-1","cert_serial":"1A2B"}`,
		`not json`,
		`{"time":"2026-12-25T21:02:00Z","level":"INFO","msg":"cell gateway: cell connected","cell_id":"cell-0","cert_serial":"FF"}`,
	}, "\n")
	got := GatewayConnections(logs)
	if len(got) != 2 || got[0].CellID != "cell-1" || got[0].Serial != "1A2B" || !got[0].Time.Equal(time.Date(2026, 12, 25, 21, 1, 0, 5e8, time.UTC)) || got[1].CellID != "cell-0" {
		t.Errorf("GatewayConnections = %+v", got)
	}
}

func TestSerialHex_IsTheGatewaysForm(t *testing.T) {
	if got := SerialHex(&x509.Certificate{SerialNumber: big.NewInt(0x1a2b)}); got != "1A2B" {
		t.Errorf("SerialHex = %s, want 1A2B", got)
	}
}

// A renewal is what `cmctl renew` asks: the Certificate's Issuing condition set to True,
// in place of one it already has, on the status of the version read.
func TestRenewCertificate_SetsTheIssuingConditionInPlace(t *testing.T) {
	var patched string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "get certificate creds") {
			return `{"metadata":{"resourceVersion":"42"},"status":{"conditions":[` +
				`{"type":"Ready","status":"True","reason":"Ready"},` +
				`{"type":"Issuing","status":"False","reason":"Failed","message":"vault down"}]}}`, nil
		}
		patched = joined
		return "", nil
	}
	if err := RenewCertificate(context.Background(), kubectl, "cell-1", "loop-runtime-system", "creds", time.Date(2026, 12, 25, 21, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--context cell-1", "-n loop-runtime-system", "patch certificate creds", "--subresource=status", "--type=merge",
		`"resourceVersion":"42"`, `{"reason":"Ready","status":"True","type":"Ready"}`, `"reason":"ManuallyTriggered"`, `"lastTransitionTime":"2026-12-25T21:00:00Z"`} {
		if !strings.Contains(patched, want) {
			t.Errorf("the renewal %q lacks %s", patched, want)
		}
	}
	if n := strings.Count(patched, `"type":"Issuing"`); n != 1 {
		t.Errorf("the renewal leaves %d Issuing conditions: %s", n, patched)
	}
	if strings.Contains(patched, "vault down") {
		t.Errorf("the renewal keeps the old Issuing condition: %s", patched)
	}
}

// The gateway asks for a client certificate the journey does not have: the server's
// certificate is read, verified against the CA and the name, before the gateway refuses.
func TestServedCertificate_ReadsAndVerifiesTheGatewaysCertificate(t *testing.T) {
	ca := newTestCA(t)
	serverCert, serverKey := ca.issue(t, 0xBEEF, &x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"loop-runtime-cell-gateway.loop-runtime-system.svc"}})
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{serverCert.Raw}, PrivateKey: serverKey}},
		ClientAuth:   tls.RequireAndVerifyClientCert, ClientCAs: x509.NewCertPool(), MinVersion: tls.VersionTLS13,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { _ = c.(*tls.Conn).Handshake(); _ = c.Close() }(conn)
		}
	}()
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)

	got, err := ServedCertificate(context.Background(), listener.Addr().String(), "loop-runtime-cell-gateway.loop-runtime-system.svc", roots)
	if err != nil || SerialHex(got) != "BEEF" {
		t.Fatalf("ServedCertificate = %v, %v", got, err)
	}
	if _, err := ServedCertificate(context.Background(), listener.Addr().String(), "another.name", roots); err == nil {
		t.Error("a certificate for another name was accepted")
	}
	if _, err := ServedCertificate(context.Background(), listener.Addr().String(), "loop-runtime-cell-gateway.loop-runtime-system.svc", x509.NewCertPool()); err == nil {
		t.Error("a certificate of another CA was accepted")
	}
}

// On a cell with a delivery identity, OpenBao and the cell gateway are Services with no
// selector, at the other clusters' nodes: the targets are their addresses and those nodes.
func TestPlatformTargetsOfACell_AreTheServicesAndTheNodesTheyPointAt(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "-n secrets-system get service openbao"):
			return "10.100.0.7 8200", nil
		case strings.Contains(joined, "-n secrets-system get endpointslices"):
			return "30200 10.40.0.9 10.40.0.10\n", nil
		case strings.Contains(joined, "-n loop-runtime-system get service loop-runtime-cell-gateway"):
			return "10.100.0.8 8443", nil
		case strings.Contains(joined, "-n loop-runtime-system get endpointslices"):
			return "30843 10.40.1.5\n", nil
		}
		t.Fatalf("unexpected kubectl %s", joined)
		return "", nil
	}
	got, err := PlatformTargetsOfCell(context.Background(), kubectl, "cell-1", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"OpenBao's Service 10.100.0.7:8200", "OpenBao at 10.40.0.9:30200", "OpenBao at 10.40.0.10:30200",
		"the cell gateway's Service 10.100.0.8:8443", "the cell gateway at 10.40.1.5:30843"}
	var names []string
	for _, target := range got {
		names = append(names, fmt.Sprintf("%s %s:%d", target.What, target.Host, target.Port))
	}
	if strings.Join(names, ", ") != strings.Join(want, ", ") {
		t.Errorf("targets\n%v\nwant\n%v", names, want)
	}
}

// A cell without the identity has neither Service: no target, and no error.
func TestPlatformTargetsOfACell_AreNoneWithoutTheServices(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		if !slices.Contains(args, "--ignore-not-found") {
			t.Errorf("kubectl %v fails on a cell without the Service", args)
		}
		return "", nil
	}
	got, err := PlatformTargetsOfCell(context.Background(), kubectl, "cell-0", false)
	if err != nil || len(got) != 0 {
		t.Errorf("PlatformTargetsOfCell = %v, %v", got, err)
	}
}

// A cell that must have the identity fails without either Service.
func TestPlatformTargetsOfACell_FailsWhenAnIdentityCellLacksOne(t *testing.T) {
	kubectl := func(_ context.Context, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "get service openbao"):
			return "10.100.0.7 8200", nil
		case strings.Contains(joined, "-n secrets-system get endpointslices"):
			return "30200 10.40.0.9\n", nil
		}
		return "", nil
	}
	if _, err := PlatformTargetsOfCell(context.Background(), kubectl, "cell-1", true); err == nil || !strings.Contains(err.Error(), CellGatewayService) {
		t.Errorf("PlatformTargetsOfCell = %v, want an error naming %s", err, CellGatewayService)
	}
	if got, err := PlatformTargetsOfCell(context.Background(), kubectl, "cell-0", false); err != nil || len(got) != 2 {
		t.Errorf("a cell without the identity: %v, %v", got, err)
	}
}
