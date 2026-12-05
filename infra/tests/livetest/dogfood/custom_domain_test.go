// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCustomDomainFromEnv_IsOffWithoutADomain(t *testing.T) {
	t.Setenv(CustomDomainEnv, "")
	if _, ok := CustomDomainFromEnv(); ok {
		t.Fatal("a custom domain was configured with no domain named")
	}
}

func TestCustomDomainFromEnv_ReadsWhereTheVerificationRecordIsWritten(t *testing.T) {
	t.Setenv(CustomDomainEnv, "app.customer.example")
	t.Setenv(VerifyZoneEnv, "platform.example")
	t.Setenv(VerifyRecordEnv, "_loopscale-verify.app.staging")
	t.Setenv(DNSTokenFileEnv, "/run/token")

	got, ok := CustomDomainFromEnv()

	want := CustomDomainSetup{Domain: "app.customer.example", Zone: "platform.example", Record: "_loopscale-verify.app.staging", TokenFile: "/run/token"}
	if !ok || got != want {
		t.Fatalf("CustomDomainFromEnv = %+v, %v; want %+v", got, ok, want)
	}
}

// fakeCloudflare serves the part of the Cloudflare API SetTXTRecord uses: the zone by name,
// its TXT records by name, and record writes. It keeps the records it holds.
type fakeCloudflare struct {
	t       *testing.T
	token   string
	records map[string]map[string]any // id -> record
	calls   []string
	nextID  int
}

func (f *fakeCloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":9109,"message":"Unauthorized to access requested resource"}]}`)
		return
	}
	reply := func(result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "errors": []any{}, "result": result})
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/zones":
		if r.URL.Query().Get("name") != "platform.example" {
			reply([]any{})
			return
		}
		reply([]any{map[string]any{"id": "zone-1", "name": "platform.example"}})
	case r.Method == http.MethodGet && r.URL.Path == "/zones/zone-1/dns_records":
		var out []any
		for id, rec := range f.records {
			if rec["type"] == r.URL.Query().Get("type") && rec["name"] == r.URL.Query().Get("name") {
				out = append(out, map[string]any{"id": id, "type": rec["type"], "name": rec["name"], "content": rec["content"]})
			}
		}
		reply(out)
	case r.Method == http.MethodPost && r.URL.Path == "/zones/zone-1/dns_records":
		var rec map[string]any
		_ = json.NewDecoder(r.Body).Decode(&rec)
		f.nextID++
		f.records[fmt.Sprintf("rec-%d", f.nextID)] = rec
		reply(rec)
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/zones/zone-1/dns_records/"):
		var rec map[string]any
		_ = json.NewDecoder(r.Body).Decode(&rec)
		f.records[strings.TrimPrefix(r.URL.Path, "/zones/zone-1/dns_records/")] = rec
		reply(rec)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/zones/zone-1/dns_records/"):
		delete(f.records, strings.TrimPrefix(r.URL.Path, "/zones/zone-1/dns_records/"))
		reply(map[string]any{})
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":7003,"message":"no route"}]}`)
	}
}

func newFakeCloudflare(t *testing.T) (*fakeCloudflare, DNSZone) {
	t.Helper()
	fake := &fakeCloudflare{t: t, token: "dns-token-1", records: map[string]map[string]any{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("dns-token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return fake, DNSZone{BaseURL: server.URL, Client: server.Client(), Zone: "platform.example", TokenFile: tokenFile}
}

// txtRecords is what the fake zone holds at name, as content.
func (f *fakeCloudflare) txtRecords(name string) []string {
	var out []string
	for _, rec := range f.records {
		if rec["type"] == "TXT" && rec["name"] == name {
			out = append(out, fmt.Sprint(rec["content"]))
		}
	}
	return out
}

// The platform's zone resolves at Cloudflare: a record written anywhere else is never
// answered, and the custom domain step waits for a value no resolver sees.
func TestSetTXTRecord_CreatesTheRecordInTheCloudflareZone(t *testing.T) {
	fake, dns := newFakeCloudflare(t)

	err := dns.SetTXTRecord(context.Background(), "_loopscale-verify.app.staging", "loopscale-verify=0a1b")

	if err != nil {
		t.Fatalf("SetTXTRecord: %v", err)
	}
	got := fake.txtRecords("_loopscale-verify.app.staging.platform.example")
	if len(got) != 1 || got[0] != "loopscale-verify=0a1b" {
		t.Fatalf("the zone holds %q at the name, want the one value", got)
	}
	for _, rec := range fake.records {
		if ttl, _ := rec["ttl"].(float64); ttl != verificationRecordTTL {
			t.Errorf("the record's TTL is %v, want %d", rec["ttl"], verificationRecordTTL)
		}
	}
}

func TestSetTXTRecord_LeavesOnlyTheNewValueWhereEarlierRunsWroteTheirs(t *testing.T) {
	fake, dns := newFakeCloudflare(t)
	fake.records["old-1"] = map[string]any{"type": "TXT", "name": "_loopscale-verify.app.staging.platform.example", "content": "loopscale-verify=old1"}
	fake.records["old-2"] = map[string]any{"type": "TXT", "name": "_loopscale-verify.app.staging.platform.example", "content": "loopscale-verify=old2"}
	fake.records["other"] = map[string]any{"type": "TXT", "name": "other.platform.example", "content": "keep"}

	err := dns.SetTXTRecord(context.Background(), "_loopscale-verify.app.staging", "loopscale-verify=0a1b")

	if err != nil {
		t.Fatalf("SetTXTRecord: %v", err)
	}
	if got := fake.txtRecords("_loopscale-verify.app.staging.platform.example"); len(got) != 1 || got[0] != "loopscale-verify=0a1b" {
		t.Errorf("the zone holds %q at the name, want only the new value", got)
	}
	if got := fake.txtRecords("other.platform.example"); len(got) != 1 {
		t.Errorf("a record at another name was touched: %q", got)
	}
}

func TestSetTXTRecord_NamesARefusalWithoutTheToken(t *testing.T) {
	fake, dns := newFakeCloudflare(t)
	fake.token = "another-token"

	err := dns.SetTXTRecord(context.Background(), "_x", "v")

	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("err = %v, want the refusal's status", err)
	}
	if strings.Contains(err.Error(), "dns-token-1") {
		t.Error("the error carries the token")
	}
}

func TestSetTXTRecord_FailsWhenTheTokenDoesNotSeeTheZone(t *testing.T) {
	_, dns := newFakeCloudflare(t)
	dns.Zone = "elsewhere.example"

	err := dns.SetTXTRecord(context.Background(), "_x", "v")

	if err == nil || !strings.Contains(err.Error(), "elsewhere.example") {
		t.Fatalf("err = %v, want one that names the zone it could not find", err)
	}
}

func TestEngine_DomainCallsCarryAnIdempotencyKeyAndDecodeTheRecords(t *testing.T) {
	stub, env := newEngineStub(t)
	stub.answers["POST /engine/api/v1/domains"] = stubAnswer{201, `{"domain":"app.customer.example","status":"pending_verification","cname_target":"cname.edge.example","verification":{"txt_name":"_loopscale-verify.app.customer.example","txt_value":"loopscale-verify=0a1b"}}`}
	stub.answers["GET /engine/api/v1/domains/app.customer.example"] = stubAnswer{200, `{"domain":"app.customer.example","status":"active","tls":{"status":"issued","expires_at":"2027-02-24T11:50:24Z"}}`}
	stub.answers["GET /engine/api/v1/domains"] = stubAnswer{200, `{"domains":[{"domain":"app.customer.example","status":"pending_verification","cname_target":"cname.edge.example","verification":{"txt_name":"_loopscale-verify.app.customer.example","txt_value":"loopscale-verify=0a1b"}}],"total":1}`}
	engine := NewEngine(env, "token-1")
	ctx := context.Background()

	created, err := engine.AddDomain(ctx, "app.customer.example", "staging-validate", "app", "production")
	if err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if created.Verification == nil || created.Verification.TXTValue != "loopscale-verify=0a1b" || created.CNAMETarget != "cname.edge.example" {
		t.Errorf("created = %+v", created)
	}
	if body := stub.bodies["POST /engine/api/v1/domains"]; body["app"] != "app" || body["project"] != "staging-validate" || body["environment"] != "production" {
		t.Errorf("POST body = %v", body)
	}

	read, err := engine.GetDomain(ctx, "app.customer.example")
	if err != nil {
		t.Fatalf("GetDomain: %v", err)
	}
	wantExpiry := time.Date(2027, 2, 24, 11, 50, 24, 0, time.UTC)
	if read.TLS == nil || read.TLS.Status != "issued" || read.TLS.ExpiresAt == nil || !read.TLS.ExpiresAt.Equal(wantExpiry) {
		t.Errorf("read.TLS = %+v", read.TLS)
	}

	listed, err := engine.ListDomains(ctx)
	if err != nil || len(listed) != 1 || listed[0].Verification == nil {
		t.Fatalf("ListDomains = %+v, %v", listed, err)
	}

	if _, err := engine.GetDomain(ctx, "gone.customer.example"); !IsNotFound(err) {
		t.Errorf("a missing domain answered %v, want a not-found error", err)
	}
}

func TestForwardedPort_ReadsThePortKubectlChose(t *testing.T) {
	port, ok := forwardedPort("Forwarding from 127.0.0.1:43127 -> 8443")
	if !ok || port != "43127" {
		t.Errorf("forwardedPort = %q, %v; want 43127", port, ok)
	}
	if _, ok := forwardedPort("Forwarding from [::1]:43127 -> 8443"); ok {
		t.Error("the IPv6 line was taken for the address the request dials")
	}
	if _, ok := forwardedPort("error: unable to forward port"); ok {
		t.Error("an error line was taken for a forwarded port")
	}
}
