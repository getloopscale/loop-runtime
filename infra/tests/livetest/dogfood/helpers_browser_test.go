// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoadSession_ReadsTheFileTheVariableNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session")
	if err := os.WriteFile(path, []byte("abc123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(SessionPathEnv, path)
	got, err := LoadSession()
	if err != nil || got != "abc123" {
		t.Fatalf("LoadSession() = %q, %v; want abc123", got, err)
	}
}

func TestLoadSession_RefusesAnUnsetVariableAndAnEmptyFile(t *testing.T) {
	t.Setenv(SessionPathEnv, "")
	if _, err := LoadSession(); err == nil || !strings.Contains(err.Error(), SessionPathEnv) {
		t.Fatalf("an unset variable gave %v; want an error that names it", err)
	}
	path := filepath.Join(t.TempDir(), "session")
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(SessionPathEnv, path)
	if _, err := LoadSession(); err == nil {
		t.Fatal("an empty session file was accepted")
	}
}

func TestBrowser_SendsTheSessionAndHandsBackTheRedirect(t *testing.T) {
	var cookie string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("ory_kratos_session"); err == nil {
			cookie = c.Value
		}
		http.Redirect(w, r, "/next?step=2", http.StatusFound)
	}))
	defer server.Close()
	env := Env{AuthBaseURL: server.URL, CloudBaseURL: server.URL, AppBaseURL: server.URL}
	browser, err := NewBrowser(env, "the-session")
	if err != nil {
		t.Fatal(err)
	}
	answer, err := browser.Do(context.Background(), "GET", server.URL+"/start", "text/html", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if answer.Status != http.StatusFound || answer.Location != server.URL+"/next?step=2" {
		t.Fatalf("got status %d and location %q; want 302 and the absolute redirect, not followed", answer.Status, answer.Location)
	}
	if cookie != "the-session" {
		t.Fatalf("the request carried session %q", cookie)
	}
}

func TestBrowser_RefusesAHostOutsideTheEnvironment(t *testing.T) {
	env := Env{AuthBaseURL: "https://auth.example.test", CloudBaseURL: "https://cloud.example.test", AppBaseURL: "https://app.example.test"}
	browser, err := NewBrowser(env, "the-session")
	if err != nil {
		t.Fatal(err)
	}
	_, err = browser.Do(context.Background(), "GET", "https://github.com/login/oauth/authorize", "text/html", nil, false)
	if err == nil || !strings.Contains(err.Error(), "outside the environment") {
		t.Fatalf("a request to another host gave %v; want a refusal", err)
	}
}

// loop-console exchanges at most 10 sessions a minute per client address, and every journey
// group of a staging run comes from the same host. On 77f3c2b team-roles was refused with 429
// while the other groups exchanged their own sessions; the exchange waits for the window the
// answer names and asks again.
func TestBrowser_ExchangeSessionWaitsOutTheRateLimitWindow(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10))
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"RATE_LIMITED"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"the-token"}`))
	}))
	defer server.Close()
	env := Env{AuthBaseURL: server.URL, CloudBaseURL: server.URL, AppBaseURL: server.URL}
	browser, err := NewBrowser(env, "the-session")
	if err != nil {
		t.Fatal(err)
	}

	answer, err := browser.ExchangeSession(context.Background(), env)

	if err != nil {
		t.Fatal(err)
	}
	if answer.Status != http.StatusOK || calls != 2 {
		t.Fatalf("got status %d after %d calls; want 200 after waiting out one 429", answer.Status, calls)
	}
}

// The wait is bounded: a limiter that never lets the exchange through ends in its 429,
// not in a journey that hangs until the suite times out.
func TestBrowser_ExchangeSessionGivesUpWhenTheContextEnds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	env := Env{AuthBaseURL: server.URL, CloudBaseURL: server.URL, AppBaseURL: server.URL}
	browser, err := NewBrowser(env, "the-session")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	answer, err := browser.ExchangeSession(ctx, env)

	if err == nil && answer.Status != http.StatusTooManyRequests {
		t.Fatalf("got status %d and no error; want the 429 or the context's error", answer.Status)
	}
}

// The console-admin journey signs in as the staging console account, whose password is a
// file on the host (#706).
func TestLoadConsoleAdmin_ReadsTheAddressAndThePasswordFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("the-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ConsoleAdminEmailEnv, "admin@getloopscale.com")
	t.Setenv(ConsoleAdminPasswordFileEnv, path)

	email, password, err := LoadConsoleAdmin()

	if err != nil || email != "admin@getloopscale.com" || password != "the-password" {
		t.Fatalf("LoadConsoleAdmin() = %q, password of %d bytes, %v; want the address and the file less its final newline", email, len(password), err)
	}
}

func TestLoadConsoleAdmin_RefusesWhatItCannotUse(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, vars := range map[string][2]string{
		"no address":       {"", empty},
		"no password file": {"admin@getloopscale.com", ""},
		"missing file":     {"admin@getloopscale.com", filepath.Join(t.TempDir(), "absent")},
		"empty file":       {"admin@getloopscale.com", empty},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(ConsoleAdminEmailEnv, vars[0])
			t.Setenv(ConsoleAdminPasswordFileEnv, vars[1])
			if _, _, err := LoadConsoleAdmin(); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// SignIn runs the Kratos browser login flow with the password method, as the console's
// sign-in form does, and keeps the session cookie Kratos sets.
func TestSignIn_SubmitsThePasswordMethodToTheFlowAction(t *testing.T) {
	var submitted map[string]any
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/self-service/login/browser":
			_, _ = w.Write([]byte(`{"id":"f1","ui":{"action":"` + server.URL + `/self-service/login?flow=f1","nodes":[{"attributes":{"name":"csrf_token","value":"the-csrf"}}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/self-service/login" && r.URL.Query().Get("flow") == "f1":
			_ = json.NewDecoder(r.Body).Decode(&submitted)
			http.SetCookie(w, &http.Cookie{Name: "ory_kratos_session", Value: "new-session", Path: "/"})
			_, _ = w.Write([]byte(`{"session":{"active":true}}`))
		case r.URL.Path == "/sessions/whoami":
			c, err := r.Cookie("ory_kratos_session")
			if err != nil || c.Value != "new-session" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"active":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	env := Env{AuthBaseURL: server.URL, CloudBaseURL: server.URL, AppBaseURL: server.URL}

	browser, answer, err := SignIn(context.Background(), env, "admin@getloopscale.com", "the-password")

	if err != nil || answer.Status != http.StatusOK {
		t.Fatalf("SignIn = %d, %v", answer.Status, err)
	}
	want := map[string]any{"method": "password", "identifier": "admin@getloopscale.com", "password": "the-password", "csrf_token": "the-csrf"}
	for k, v := range want {
		if submitted[k] != v {
			t.Errorf("the flow got %s = %v, want %v", k, submitted[k], v)
		}
	}
	whoami, err := browser.Do(context.Background(), http.MethodGet, server.URL+"/sessions/whoami", "application/json", nil, false)
	if err != nil || whoami.Status != http.StatusOK {
		t.Errorf("the browser does not hold the session it signed in with: %d, %v", whoami.Status, err)
	}
}
