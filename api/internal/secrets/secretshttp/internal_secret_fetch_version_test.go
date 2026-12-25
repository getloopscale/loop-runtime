// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package secretshttp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
)

const pinnedVersion = "3f2b8c1e-6a4d-4e0f-9b7a-1c2d3e4f5a6b"

// mockVersionReader serves versionsByKey, keyed tenantID:versionID:secretName, and
// ErrSecretVersionRevoked for the versions in revoked.
type mockVersionReader struct {
	versionsByKey map[string][]byte
	revoked       map[string]bool
	calls         int
}

func (m *mockVersionReader) ReadSecretVersion(_ context.Context, tenantID, versionID, secretName string) ([]byte, error) {
	m.calls++
	if m.revoked[versionID] {
		return nil, ErrSecretVersionRevoked
	}
	p, ok := m.versionsByKey[tenantID+":"+versionID+":"+secretName]
	if !ok {
		return nil, ErrSecretNotFound
	}
	return p, nil
}

func versionFetch(t *testing.T, deps SecretFetchHandlerDeps, property, cell string) (*http.Response, secretFetchResponse) {
	t.Helper()
	srv := newTestServerWithCrossCluster(t, deps, &auth.TokenReviewResult{Authenticated: true, Username: "system:serviceaccount:external-secrets:eso"})
	t.Cleanup(srv.Close)
	resp, err := http.DefaultClient.Do(newAuthedRequest(http.MethodPost, srv.URL+"/internal/v1/secret-fetch/tenant-a/"+property, cell))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	var body secretFetchResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
	}
	return resp, body
}

func versionDeps(versions *mockVersionReader, audit *mockAuditWriter) SecretFetchHandlerDeps {
	return SecretFetchHandlerDeps{
		TenantBinding: &mockTenantBinding{cellByTenant: map[string]string{"tenant-a": "cell-1"}},
		SecretReader:  &mockSecretReader{plaintextByKey: map[string][]byte{"tenant-a:web:production:DB_URL": []byte("current")}},
		VersionReader: versions,
		AuditWriter:   audit,
	}
}

// `NAME.<versionID>` reads the pinned version, never the scope's current value, and the
// audit record names the version.
func TestSecretFetch_PinnedVersionServesItsOwnValue(t *testing.T) {
	versions := &mockVersionReader{versionsByKey: map[string][]byte{"tenant-a:" + pinnedVersion + ":DB_URL": []byte("pinned")}}
	audit := &mockAuditWriter{}
	resp, body := versionFetch(t, versionDeps(versions, audit), "DB_URL."+pinnedVersion, "cell-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if got, _ := base64.StdEncoding.DecodeString(body.PlaintextB64); string(got) != "pinned" {
		t.Errorf("served %q, want the pinned version's value", got)
	}
	if len(audit.events) != 1 || audit.events[0].Version != pinnedVersion || audit.events[0].EventType != "secret.read.broker" {
		t.Errorf("audit = %+v, want one read naming version %s", audit.events, pinnedVersion)
	}
}

// A revoked version answers 410: External Secrets gets nothing to write into the Secret.
func TestSecretFetch_RevokedVersionIsGone(t *testing.T) {
	versions := &mockVersionReader{
		versionsByKey: map[string][]byte{"tenant-a:" + pinnedVersion + ":DB_URL": []byte("leaked")},
		revoked:       map[string]bool{pinnedVersion: true},
	}
	resp, _ := versionFetch(t, versionDeps(versions, &mockAuditWriter{}), "DB_URL."+pinnedVersion, "cell-1")
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("status %d, want 410", resp.StatusCode)
	}
}

// The cell↔tenant binding holds for a pinned version as for the current value: another
// cell's credential reads nothing, and the store is never asked.
func TestSecretFetch_PinnedVersionOfAnotherCellsTenantIsForbidden(t *testing.T) {
	versions := &mockVersionReader{versionsByKey: map[string][]byte{"tenant-a:" + pinnedVersion + ":DB_URL": []byte("pinned")}}
	audit := &mockAuditWriter{}
	resp, _ := versionFetch(t, versionDeps(versions, audit), "DB_URL."+pinnedVersion, "cell-0")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d, want 403", resp.StatusCode)
	}
	if versions.calls != 0 {
		t.Errorf("the store was asked %d times for another cell's tenant", versions.calls)
	}
	if len(audit.events) != 1 || audit.events[0].EventType != "cross_tenant_attempt" || audit.events[0].Version != pinnedVersion {
		t.Errorf("audit = %+v, want one cross_tenant_attempt naming the version", audit.events)
	}
}

// Only a canonical UUID makes the two-part form; anything else is refused before any read.
func TestSecretFetch_MalformedVersionIsRefused(t *testing.T) {
	versions := &mockVersionReader{}
	for _, property := range []string{"DB_URL.not-a-uuid", "DB_URL." + "3F2B8C1E-6A4D-4E0F-9B7A-1C2D3E4F5A6B", "DB_URL"} {
		resp, _ := versionFetch(t, versionDeps(versions, &mockAuditWriter{}), property, "cell-1")
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", property, resp.StatusCode)
		}
	}
	if versions.calls != 0 {
		t.Errorf("a malformed property reached the store %d times", versions.calls)
	}
}

// The three-part form the old delivery path's ExternalSecrets use keeps serving the scope's
// current value.
func TestSecretFetch_CurrentValueFormIsUnchanged(t *testing.T) {
	versions := &mockVersionReader{}
	resp, body := versionFetch(t, versionDeps(versions, &mockAuditWriter{}), "DB_URL.web.production", "cell-1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if got, _ := base64.StdEncoding.DecodeString(body.PlaintextB64); string(got) != "current" || versions.calls != 0 {
		t.Errorf("served %q with %d version reads; want the current value and none", got, versions.calls)
	}
}
