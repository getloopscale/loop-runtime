// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/getloopscale/contracts/serviceauth"
)

// v2Fixture is an API that trusts one key for loop-console and another for the platform
// MCP server, and a handler that records what it saw.
type v2Fixture struct {
	consolePriv, mcpPriv ed25519.PrivateKey
	seen                 *UserContext
	seenBody             string
	handler              http.Handler
}

func newV2Fixture(t *testing.T, cfg Config) *v2Fixture {
	t.Helper()
	consolePub, consolePriv, _ := ed25519.GenerateKey(rand.Reader)
	mcpPub, mcpPriv, _ := ed25519.GenerateKey(rand.Reader)
	f := &v2Fixture{consolePriv: consolePriv, mcpPriv: mcpPriv}
	cfg.ServiceSecret = "shared-secret"
	cfg.Ed25519PublicKeys = []ed25519.PublicKey{consolePub}
	cfg.SignerPublicKeys = map[string][]ed25519.PublicKey{"loop-runtime-mcp": {mcpPub}}
	store := &stubMembershipStore{memberships: []TenantMembership{{TenantID: "tn-svc", Role: "admin"}}}
	f.handler = NewAuthenticator(cfg).MiddlewareWithTTL(&stubValidator{}, store, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen = GetUserContext(r.Context())
		b, _ := io.ReadAll(r.Body)
		f.seenBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	return f
}

// serviceRequest is a request through the service path, unsigned.
func serviceRequest(method, target, body string) *http.Request {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	r.Header.Set("X-Service-Auth", "shared-secret")
	r.Header.Set("X-Loop-Runtime-User-ID", "svc-user")
	r.Header.Set("X-Loop-Runtime-Tenant", "tn-svc")
	return r
}

func signV2(t *testing.T, r *http.Request, priv ed25519.PrivateKey, signer string) {
	t.Helper()
	if err := serviceauth.SignRequestV2(priv, signer, r, "svc-user", "tn-svc", time.Now()); err != nil {
		t.Fatalf("SignRequestV2: %v", err)
	}
}

func (f *v2Fixture) serve(r *http.Request) int {
	f.seen, f.seenBody = nil, ""
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	return rec.Code
}

func TestAV2SignatureFromTheConsoleIsAccepted(t *testing.T) {
	f := newV2Fixture(t, Config{})
	r := serviceRequest(http.MethodPost, "/api/v1/projects?env=prod", `{"name":"web"}`)
	r.Header.Set("X-Loop-Runtime-Client", "mcp/c-1")
	signV2(t, r, f.consolePriv, "loop-console")
	if code := f.serve(r); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	if f.seen.Signer != "loop-console" || f.seen.Client != "mcp/c-1" {
		t.Errorf("signer %q, client %q; want loop-console and mcp/c-1", f.seen.Signer, f.seen.Client)
	}
	if f.seenBody != `{"name":"web"}` {
		t.Errorf("handler read body %q; the verifier must put the body back", f.seenBody)
	}
}

func TestAV2SignatureFromTheMCPServerIsAcceptedWithItsOwnKey(t *testing.T) {
	f := newV2Fixture(t, Config{})
	r := serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV2(t, r, f.mcpPriv, "loop-runtime-mcp")
	if code := f.serve(r); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	if f.seen.Signer != "loop-runtime-mcp" {
		t.Errorf("signer %q, want loop-runtime-mcp", f.seen.Signer)
	}
}

func TestAV2RequestChangedAfterSigningIsRefused(t *testing.T) {
	cases := map[string]func(r *http.Request) *http.Request{
		"query": func(r *http.Request) *http.Request {
			r.URL.RawQuery = "env=staging"
			return r
		},
		"body": func(r *http.Request) *http.Request {
			r.Body = io.NopCloser(strings.NewReader(`{"name":"evil"}`))
			r.ContentLength = int64(len(`{"name":"evil"}`))
			return r
		},
		"client header": func(r *http.Request) *http.Request {
			r.Header.Set("X-Loop-Runtime-Client", "mcp/someone-else")
			return r
		},
		"client header removed": func(r *http.Request) *http.Request {
			r.Header.Del("X-Loop-Runtime-Client")
			return r
		},
		"signer header": func(r *http.Request) *http.Request {
			r.Header.Set("X-Loop-Runtime-Signer", "loop-runtime-mcp")
			return r
		},
	}
	for name, tamper := range cases {
		t.Run(name, func(t *testing.T) {
			f := newV2Fixture(t, Config{})
			r := serviceRequest(http.MethodPost, "/api/v1/projects?env=prod", `{"name":"web"}`)
			r.Header.Set("X-Loop-Runtime-Client", "mcp/c-1")
			signV2(t, r, f.consolePriv, "loop-console")
			if code := f.serve(tamper(r)); code != http.StatusUnauthorized {
				t.Fatalf("status %d after changing the %s, want 401", code, name)
			}
		})
	}
}

// A key is trusted only for the service it belongs to: the MCP server's key cannot sign
// as loop-console, and a signer the API has no key for is refused.
func TestAV2SignatureIsCheckedAgainstTheNamedSignersKeysOnly(t *testing.T) {
	cases := map[string]struct {
		key    func(f *v2Fixture) ed25519.PrivateKey
		signer string
	}{
		"MCP key signing as loop-console": {func(f *v2Fixture) ed25519.PrivateKey { return f.mcpPriv }, "loop-console"},
		"console key signing as the MCP":  {func(f *v2Fixture) ed25519.PrivateKey { return f.consolePriv }, "loop-runtime-mcp"},
		"a signer with no key":            {func(f *v2Fixture) ed25519.PrivateKey { return f.consolePriv }, "loop-unknown"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newV2Fixture(t, Config{})
			r := serviceRequest(http.MethodGet, "/api/v1/projects", "")
			signV2(t, r, c.key(f), c.signer)
			if code := f.serve(r); code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", code)
			}
		})
	}
}

// signForged signs a canonical v2 payload directly, past SignV2's input checks, as an
// attacker holding the key could.
func signForged(t *testing.T, r *http.Request, priv ed25519.PrivateKey, in serviceauth.PayloadInputV2) {
	t.Helper()
	sig := ed25519.Sign(priv, []byte(serviceauth.CanonicalPayloadV2(in)))
	r.Header.Set("X-Loop-Runtime-Signature", base64.StdEncoding.EncodeToString(sig))
	r.Header.Set("X-Loop-Runtime-Timestamp", strconv.FormatInt(in.Timestamp, 10))
	r.Header.Set("X-Loop-Runtime-Nonce", in.Nonce)
	r.Header.Set("X-Loop-Runtime-Signer", in.Signer)
	r.Header.Set("X-Loop-Runtime-Signature-Version", "2")
}

// UNSIGNED-PAYLOAD is for bodies above the digest limit. A small request signed that way
// would leave its body free to change, so it is refused whatever length was signed.
func TestUnsignedPayloadOnASmallBodyIsRefused(t *testing.T) {
	for _, signedLength := range []int64{14, serviceauth.MaxDigestedBodyBytes + 1} {
		t.Run(strconv.FormatInt(signedLength, 10), func(t *testing.T) {
			f := newV2Fixture(t, Config{})
			r := serviceRequest(http.MethodPost, "/api/v1/projects", `{"name":"web"}`)
			signForged(t, r, f.consolePriv, serviceauth.PayloadInputV2{
				Signer: "loop-console", UserID: "svc-user", TenantID: "tn-svc",
				Timestamp: time.Now().Unix(), Nonce: "n-" + strconv.FormatInt(signedLength, 10),
				Method: http.MethodPost, Path: "/api/v1/projects",
				BodyDigest: serviceauth.UnsignedPayload, BodyLength: signedLength,
			})
			if code := f.serve(r); code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", code)
			}
		})
	}
}

// A body above the digest limit with a declared length streams through unhashed, and the
// handler reads all of it.
func TestALargeBodySignedAsUnsignedPayloadIsAccepted(t *testing.T) {
	f := newV2Fixture(t, Config{})
	size := serviceauth.MaxDigestedBodyBytes + 1
	r := serviceRequest(http.MethodPost, "/api/v1/source/upload", "")
	r.Body = io.NopCloser(io.LimitReader(zeros{}, size))
	r.ContentLength = size
	signV2(t, r, f.consolePriv, "loop-console")
	if code := f.serve(r); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	if int64(len(f.seenBody)) != size {
		t.Fatalf("handler read %d bytes, want %d", len(f.seenBody), size)
	}
}

// A body of unknown length above the limit cannot be verified, so it is refused.
func TestAnOversizedBodyOfUnknownLengthIsRefused(t *testing.T) {
	f := newV2Fixture(t, Config{})
	r := serviceRequest(http.MethodPost, "/api/v1/projects", "")
	signV2(t, r, f.consolePriv, "loop-console")
	r.Body = io.NopCloser(io.LimitReader(zeros{}, serviceauth.MaxDigestedBodyBytes+1))
	r.ContentLength = -1
	if code := f.serve(r); code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", code)
	}
}

func TestAnUnknownSignatureVersionIsRefused(t *testing.T) {
	f := newV2Fixture(t, Config{})
	r := serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV2(t, r, f.consolePriv, "loop-console")
	r.Header.Set("X-Loop-Runtime-Signature-Version", "3")
	if code := f.serve(r); code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", code)
	}
}

// signV1 signs r with the v1 payload, which covers neither the query, the body nor the
// client header.
func signV1(t *testing.T, r *http.Request, priv ed25519.PrivateKey, nonce string) {
	t.Helper()
	sig, ts, n := signedHeaders(t, priv, "svc-user", "tn-svc", r.Method, r.URL.Path, time.Now(), nonce)
	r.Header.Set("X-Loop-Runtime-Signature", sig)
	r.Header.Set("X-Loop-Runtime-Timestamp", ts)
	r.Header.Set("X-Loop-Runtime-Nonce", n)
}

func TestAV1SignatureIsAcceptedWhileV2IsNotRequired(t *testing.T) {
	f := newV2Fixture(t, Config{})
	r := serviceRequest(http.MethodGet, "/api/v1/projects", "")
	r.Header.Set("X-Loop-Runtime-Client", "mcp/c-1")
	signV1(t, r, f.consolePriv, "n-v1")
	if code := f.serve(r); code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	// v1 does not sign the client header, so the audit trail must not believe it.
	if f.seen.Client != "" || f.seen.Signer != "loop-console" {
		t.Errorf("client %q, signer %q; want no client and loop-console", f.seen.Client, f.seen.Signer)
	}
}

// v1 carries no signer, so only the key v1 always meant, loop-console's, verifies it.
func TestAV1SignatureWithAnotherServicesKeyIsRefused(t *testing.T) {
	f := newV2Fixture(t, Config{})
	r := serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV1(t, r, f.mcpPriv, "n-v1-mcp")
	if code := f.serve(r); code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", code)
	}
}

func TestRequiringV2RefusesV1AndUnsignedRequests(t *testing.T) {
	f := newV2Fixture(t, Config{RequireSignatureV2: true})

	v1 := serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV1(t, v1, f.consolePriv, "n-required")
	if code := f.serve(v1); code != http.StatusUnauthorized {
		t.Errorf("v1 with v2 required: status %d, want 401", code)
	}
	if code := f.serve(serviceRequest(http.MethodGet, "/api/v1/projects", "")); code != http.StatusUnauthorized {
		t.Errorf("unsigned with v2 required: status %d, want 401", code)
	}
	v2 := serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV2(t, v2, f.consolePriv, "loop-console")
	if code := f.serve(v2); code != http.StatusOK {
		t.Errorf("v2 with v2 required: status %d, want 200", code)
	}
}

// The cutover from v1 to v2 is measured per version and signer, the way the presence of
// the signature is.
func TestTheSignatureVersionSeenIsCounted(t *testing.T) {
	f := newV2Fixture(t, Config{})
	v2 := serviceAuthSignatureVersion.WithLabelValues("2", "loop-runtime-mcp")
	v1 := serviceAuthSignatureVersion.WithLabelValues("1", "loop-console")
	unknown := serviceAuthSignatureVersion.WithLabelValues("2", "unknown")
	before2, before1, beforeUnknown := testutil.ToFloat64(v2), testutil.ToFloat64(v1), testutil.ToFloat64(unknown)

	r := serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV2(t, r, f.mcpPriv, "loop-runtime-mcp")
	f.serve(r)
	r = serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV1(t, r, f.consolePriv, "n-metric")
	f.serve(r)
	r = serviceRequest(http.MethodGet, "/api/v1/projects", "")
	signV2(t, r, f.consolePriv, "made-up-signer")
	f.serve(r)

	if got := testutil.ToFloat64(v2) - before2; got != 1 {
		t.Errorf("version 2 from loop-runtime-mcp counted %v times, want 1", got)
	}
	if got := testutil.ToFloat64(v1) - before1; got != 1 {
		t.Errorf("version 1 counted %v times, want 1", got)
	}
	// A signer name the API does not know is counted as unknown, so a caller cannot grow
	// the metric's label set.
	if got := testutil.ToFloat64(unknown) - beforeUnknown; got != 1 {
		t.Errorf("unknown signer counted %v times, want 1", got)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
