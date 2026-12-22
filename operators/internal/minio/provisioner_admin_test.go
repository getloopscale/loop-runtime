// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package minio

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/minio/madmin-go/v3"
)

// adminServer answers the MinIO admin API: user-info with the given status
// and error code, a policy attach, and 200 for every other call, counting
// user creations.
func adminServer(t *testing.T, userInfoStatus int, userInfoCode string) (*AdminProvisioner, *atomic.Int32) {
	t.Helper()
	var addUser atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/user-info"):
			w.WriteHeader(userInfoStatus)
			if userInfoCode != "" {
				_, _ = w.Write([]byte(`{"Code":"` + userInfoCode + `","Message":"` + userInfoCode + `"}`))
			} else {
				_, _ = w.Write([]byte(`{"status":"enabled"}`))
			}
		case strings.HasSuffix(r.URL.Path, "/add-user"):
			addUser.Add(1)
		case strings.Contains(r.URL.Path, "/policy/attach"):
			// The attach response is encrypted with the caller's secret.
			body, err := madmin.EncryptData("secret12345", []byte(`{}`))
			if err != nil {
				t.Errorf("encrypt attach response: %v", err)
			}
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(srv.Close)
	p, err := NewAdminProvisioner(AdminConfig{Endpoint: srv.URL, AccessKey: "admin", SecretKey: "secret12345"})
	if err != nil {
		t.Fatalf("NewAdminProvisioner: %v", err)
	}
	return p, &addUser
}

// A failed existence check is not "the user is absent": treating it so would
// add the user again with a fresh secret, rotating credentials under
// in-flight builds.
func TestEnsureTenantCredentials_FailsWhenTheExistenceCheckFails(t *testing.T) {
	p, addUser := adminServer(t, http.StatusForbidden, "AccessDenied")

	_, _, err := p.EnsureTenantCredentials(context.Background(), "acme")

	if err == nil {
		t.Fatal("EnsureTenantCredentials succeeded although the user lookup failed")
	}
	if addUser.Load() != 0 {
		t.Fatalf("add-user called %d time(s) after a failed lookup; it must not rotate credentials", addUser.Load())
	}
}

func TestEnsureTenantCredentials_CreatesTheUserWhenMinIOSaysItDoesNotExist(t *testing.T) {
	p, addUser := adminServer(t, http.StatusNotFound, "XMinioAdminNoSuchUser")

	_, secret, err := p.EnsureTenantCredentials(context.Background(), "acme")

	if err != nil {
		t.Fatalf("EnsureTenantCredentials: %v", err)
	}
	if addUser.Load() != 1 || secret == "" {
		t.Fatalf("add-user calls = %d, secret empty = %v; want the user created", addUser.Load(), secret == "")
	}
}

func TestEnsureTenantCredentials_KeepsAnExistingUser(t *testing.T) {
	p, addUser := adminServer(t, http.StatusOK, "")

	_, secret, err := p.EnsureTenantCredentials(context.Background(), "acme")

	if err != nil {
		t.Fatalf("EnsureTenantCredentials: %v", err)
	}
	if addUser.Load() != 0 || secret != "" {
		t.Fatalf("an existing user was re-added (calls=%d)", addUser.Load())
	}
}

func TestIsNotFoundError_ReadsMinIOErrorCodes(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{madmin.ErrorResponse{Code: "XMinioAdminNoSuchUser"}, true},
		{madmin.ErrorResponse{Code: "XMinioAdminNoSuchPolicy"}, true},
		{madmin.ErrorResponse{Code: "AccessDenied", Message: "user does not exist"}, false},
		{errors.New("resource not found"), false},
		{nil, false},
	}
	for _, c := range cases {
		if got := isNotFoundError(c.err); got != c.want {
			t.Errorf("isNotFoundError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestAdminEndpoint_TakesTLSFromTheScheme(t *testing.T) {
	cases := []struct {
		in         string
		host       string
		secure     bool
		wantsError bool
	}{
		{"minio.loop-runtime-system.svc.cluster.local:9000", "minio.loop-runtime-system.svc.cluster.local:9000", false, false},
		{"http://minio:9000", "minio:9000", false, false},
		{"https://minio.example.com", "minio.example.com", true, false},
		{"ftp://minio", "", false, true},
		{"", "", false, true},
	}
	for _, c := range cases {
		host, secure, err := adminEndpoint(c.in)
		if (err != nil) != c.wantsError || host != c.host || secure != c.secure {
			t.Errorf("adminEndpoint(%q) = (%q, %v, %v), want (%q, %v, error=%v)", c.in, host, secure, err, c.host, c.secure, c.wantsError)
		}
	}
}

// policyServer answers the admin API for an existing user and keeps the canned
// policy each reconcile writes.
func policyServer(t *testing.T) (*AdminProvisioner, *atomic.Value) {
	t.Helper()
	var policy atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/user-info"):
			_, _ = w.Write([]byte(`{"status":"enabled"}`))
		case strings.HasSuffix(r.URL.Path, "/add-canned-policy"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read policy: %v", err)
			}
			policy.Store(body)
		case strings.Contains(r.URL.Path, "/policy/attach"):
			body, err := madmin.EncryptData("secret12345", []byte(`{}`))
			if err != nil {
				t.Errorf("encrypt attach response: %v", err)
			}
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(srv.Close)
	p, err := NewAdminProvisioner(AdminConfig{Endpoint: srv.URL, AccessKey: "admin", SecretKey: "secret12345"})
	if err != nil {
		t.Fatalf("NewAdminProvisioner: %v", err)
	}
	return p, &policy
}

// allows reports whether a statement of the policy allows action on resource,
// with a ListBucket prefix when one is given. It reads only the forms the
// provisioner writes: exact actions, resources that are exact or end in "/*",
// and a StringLike s3:prefix condition ending in "/*".
func allows(t *testing.T, raw []byte, action, resource, prefix string) bool {
	t.Helper()
	var doc struct {
		Statement []struct {
			Effect    string
			Action    []string
			Resource  []string
			Condition map[string]map[string]string
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("policy is not JSON: %v\n%s", err, raw)
	}
	match := func(pattern, value string) bool {
		if strings.HasSuffix(pattern, "/*") {
			return strings.HasPrefix(value, strings.TrimSuffix(pattern, "*"))
		}
		return pattern == value
	}
	for _, st := range doc.Statement {
		if st.Effect != "Allow" || !slices.Contains(st.Action, action) {
			continue
		}
		for _, r := range st.Resource {
			if !match(r, resource) {
				continue
			}
			if want, ok := st.Condition["StringLike"]["s3:prefix"]; ok && !match(want, prefix) {
				continue
			}
			return true
		}
	}
	return false
}

// The dependency cache of a build sits in loop-runtime-build-cache under the
// tenant's prefix (cwt-cache-save/restore). The tenant's credentials must
// reach it there, and only there; a reconcile of an existing user rewrites the
// policy, so tenants provisioned before the cache bucket existed get it too.
func TestTheTenantPolicyReachesItsOwnDependencyCache(t *testing.T) {
	p, policy := policyServer(t)
	if _, _, err := p.EnsureTenantCredentials(context.Background(), "acme"); err != nil {
		t.Fatalf("EnsureTenantCredentials: %v", err)
	}
	raw, ok := policy.Load().([]byte)
	if !ok {
		t.Fatal("reconciling an existing user wrote no policy")
	}
	key := "arn:aws:s3:::loop-runtime-build-cache/acme/cache/deps/acme/shop/npm-1a2b3c.tar.gz"
	for _, action := range []string{"s3:GetObject", "s3:PutObject"} {
		if !allows(t, raw, action, key, "") {
			t.Errorf("the policy does not allow %s on the tenant's cache entry\n%s", action, raw)
		}
	}
	if !allows(t, raw, "s3:ListBucket", "arn:aws:s3:::loop-runtime-build-cache", "acme/cache/deps/") {
		t.Errorf("the policy does not allow listing the tenant's cache prefix\n%s", raw)
	}
	other := "arn:aws:s3:::loop-runtime-build-cache/globex/cache/deps/globex/shop/npm-1a2b3c.tar.gz"
	if allows(t, raw, "s3:GetObject", other, "") || allows(t, raw, "s3:ListBucket", "arn:aws:s3:::loop-runtime-build-cache", "globex/") {
		t.Errorf("the policy reaches another tenant's cache\n%s", raw)
	}
	if !allows(t, raw, "s3:GetObject", "arn:aws:s3:::loop-runtime-builds/acme/source/sha256/x.tar.gz", "") {
		t.Errorf("the policy lost the tenant's sources\n%s", raw)
	}
}

// A build reads its tenant's sources and never writes them: only the API
// publishes and removes sources, with its own credentials. The cache is the
// one place a build writes.
func TestTheTenantPolicyOnlyReadsItsSources(t *testing.T) {
	p, policy := policyServer(t)
	if _, _, err := p.EnsureTenantCredentials(context.Background(), "acme"); err != nil {
		t.Fatalf("EnsureTenantCredentials: %v", err)
	}
	raw, ok := policy.Load().([]byte)
	if !ok {
		t.Fatal("reconciling an existing user wrote no policy")
	}
	source := "arn:aws:s3:::loop-runtime-builds/acme/source/sha256/" + strings.Repeat("a", 64) + "/00000000-0000-4000-8000-000000000001.tar.gz"
	if !allows(t, raw, "s3:GetObject", source, "") {
		t.Errorf("the policy does not let a build read its source\n%s", raw)
	}
	for _, action := range []string{"s3:PutObject", "s3:DeleteObject"} {
		if allows(t, raw, action, source, "") {
			t.Errorf("the policy lets a build %s its tenant's sources\n%s", action, raw)
		}
	}
}
