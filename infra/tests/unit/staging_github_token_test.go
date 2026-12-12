// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// infra/staging/github-token.sh mints the installation tokens of the staging GitHub App
// that the host's scripts send to GitHub. Before it, every script sent one personal token,
// which shared its owner's 5,000 calls an hour with everything else that person ran, and
// the deploy of 2901b88 failed with 403 once that quota ran out.

const (
	testAppID          = "6172478"
	testInstallationID = "191785120"
)

// fakeGitHubApp is GitHub's POST /app/installations/<id>/access_tokens. It refuses a
// request whose JWT is not RS256, signed with the App's key, issued by the App and valid
// now for at most ten minutes, as GitHub does.
type fakeGitHubApp struct {
	t         *testing.T
	key       *rsa.PrivateKey
	mu        sync.Mutex
	mints     int
	expiresIn time.Duration
	refuse    bool
}

func newFakeGitHubApp(t *testing.T) *fakeGitHubApp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeGitHubApp{t: t, key: key, expiresIn: time.Hour}
}

// token is the installation token of the n-th mint.
func appToken(n int) string { return fmt.Sprintf("ghs_installation_token_%d", n) }

func (a *fakeGitHubApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/app/installations/"+testInstallationID+"/access_tokens" {
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		return
	}
	if a.refuse {
		http.Error(w, `{"message":"A JSON web token could not be decoded"}`, http.StatusUnauthorized)
		return
	}
	if problem := a.checkJWT(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); problem != "" {
		a.t.Errorf("the token request's JWT: %s", problem)
		http.Error(w, `{"message":"`+problem+`"}`, http.StatusUnauthorized)
		return
	}
	a.mints++
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token":      appToken(a.mints),
		"expires_at": time.Now().UTC().Add(a.expiresIn).Format(time.RFC3339),
	})
}

func (a *fakeGitHubApp) checkJWT(jwt string) string {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return "not a JWT"
	}
	decode := func(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }
	rawHeader, err := decode(parts[0])
	if err != nil {
		return "header is not base64url: " + err.Error()
	}
	var header map[string]string
	if json.Unmarshal(rawHeader, &header) != nil || header["alg"] != "RS256" {
		return fmt.Sprintf("header %s is not RS256", rawHeader)
	}
	sig, err := decode(parts[2])
	if err != nil {
		return "signature is not base64url"
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&a.key.PublicKey, crypto.SHA256, digest[:], sig) != nil {
		return "the signature is not the App key's"
	}
	rawClaims, err := decode(parts[1])
	if err != nil {
		return "claims are not base64url"
	}
	var claims struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(rawClaims, &claims); err != nil {
		return fmt.Sprintf("claims %s: %v", rawClaims, err)
	}
	now := time.Now().Unix()
	switch {
	case claims.Iss != testAppID:
		return fmt.Sprintf("iss is %q, want the App id %s", claims.Iss, testAppID)
	case claims.Iat > now:
		return "iat is in the future"
	case claims.Exp <= now:
		return "the JWT has expired"
	case claims.Exp-claims.Iat > 600:
		return fmt.Sprintf("the JWT lives %d seconds; GitHub takes at most 600", claims.Exp-claims.Iat)
	}
	return ""
}

func (a *fakeGitHubApp) mintCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mints
}

// appFiles writes the App's configuration and key as the host keeps them
// (/etc/loop-runtime-staging/github-deploy-app.json and .pem) and returns the variables
// that point github-token.sh at them, at the API and at a cache of the test's own.
func (a *fakeGitHubApp) appFiles(t *testing.T, api string) []string {
	t.Helper()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "github-deploy-app.pem")
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(a.key)})
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "github-deploy-app.json")
	body := fmt.Sprintf(`{"app_id": %s, "client_id": "Iv23liTest", "installation_id": %s, "private_key_file": %q}`, testAppID, testInstallationID, keyFile)
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{
		"GITHUB_APP_CONFIG=" + config,
		"GITHUB_APP_API=" + api,
		"GITHUB_APP_TOKEN_CACHE=" + filepath.Join(t.TempDir(), "cache", "github-app-token.json"),
	}
}

func githubToken(t *testing.T, env []string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/github-token.sh"))
	cmd.Env = append(os.Environ(), env...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

func cacheOf(env []string) string {
	for _, v := range env {
		if strings.HasPrefix(v, "GITHUB_APP_TOKEN_CACHE=") {
			return strings.TrimPrefix(v, "GITHUB_APP_TOKEN_CACHE=")
		}
	}
	return ""
}

func TestGitHubTokenMintsAnInstallationTokenWithTheAppsJWT(t *testing.T) {
	app := newFakeGitHubApp(t)
	server := httptest.NewServer(app)
	defer server.Close()
	env := app.appFiles(t, server.URL)

	out, errOut, err := githubToken(t, env)

	if err != nil {
		t.Fatalf("github-token.sh failed: %v\n%s", err, errOut)
	}
	if out != appToken(1) {
		t.Errorf("printed %q, want the installation token %q alone", out, appToken(1))
	}
	if strings.Contains(errOut, appToken(1)) {
		t.Errorf("the token reached stderr, which lands in the logs: %q", errOut)
	}
	info, err := os.Stat(cacheOf(env))
	if err != nil {
		t.Fatalf("no cached token: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the cached token is mode %v, want 0600", info.Mode().Perm())
	}
}

func TestGitHubTokenReusesItsTokenUntilFiveMinutesBeforeItExpires(t *testing.T) {
	app := newFakeGitHubApp(t)
	server := httptest.NewServer(app)
	defer server.Close()
	env := app.appFiles(t, server.URL)

	first, _, err := githubToken(t, env)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := githubToken(t, env)
	if err != nil {
		t.Fatal(err)
	}
	if first != second || app.mintCount() != 1 {
		t.Fatalf("two calls an hour before expiry minted %d tokens (%q, %q), want one reused", app.mintCount(), first, second)
	}

	// A token four minutes from its expiry could die in the middle of a call: a new one.
	cache := cacheOf(env)
	data, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	var cached map[string]string
	if err := json.Unmarshal(data, &cached); err != nil {
		t.Fatalf("the cache is not JSON: %v", err)
	}
	cached["expires_at"] = time.Now().UTC().Add(4 * time.Minute).Format(time.RFC3339)
	data, _ = json.Marshal(cached)
	if err := os.WriteFile(cache, data, 0o600); err != nil {
		t.Fatal(err)
	}
	third, _, err := githubToken(t, env)
	if err != nil {
		t.Fatal(err)
	}
	if third != appToken(2) || app.mintCount() != 2 {
		t.Errorf("a token 4 minutes from expiry was reused: got %q after %d mints", third, app.mintCount())
	}
}

// Until the first deploy with the App writes its statuses, the host keeps its old token,
// and a host without the App's files goes on with it.
func TestGitHubTokenFallsBackToTheTokenFileWithoutAnApp(t *testing.T) {
	fallback := filepath.Join(t.TempDir(), "github-status-token")
	if err := os.WriteFile(fallback, []byte("github_pat_old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"GITHUB_APP_CONFIG=" + filepath.Join(t.TempDir(), "absent.json"),
		"GITHUB_APP_FALLBACK_TOKEN_FILE=" + fallback,
		"GITHUB_APP_TOKEN_CACHE=" + filepath.Join(t.TempDir(), "cache.json"),
	}

	out, errOut, err := githubToken(t, env)

	if err != nil || out != "github_pat_old" {
		t.Fatalf("got %q, %v (%s); want the token file's token", out, err, errOut)
	}
}

func TestGitHubTokenFallsBackWhenGitHubRefusesTheApp(t *testing.T) {
	app := newFakeGitHubApp(t)
	app.refuse = true
	server := httptest.NewServer(app)
	defer server.Close()
	env := app.appFiles(t, server.URL)

	if out, _, err := githubToken(t, env); err == nil {
		t.Fatalf("a refused App with no fallback printed %q and exited 0", out)
	}

	fallback := filepath.Join(t.TempDir(), "github-status-token")
	if err := os.WriteFile(fallback, []byte("github_pat_old"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := githubToken(t, append(env, "GITHUB_APP_FALLBACK_TOKEN_FILE="+fallback))
	if err != nil || out != "github_pat_old" {
		t.Fatalf("got %q, %v; want the fallback token", out, err)
	}
	if !strings.Contains(errOut, "401") || !strings.Contains(errOut, fallback) {
		t.Errorf("the fallback is silent; stderr should name GitHub's answer and the file used: %q", errOut)
	}
}
