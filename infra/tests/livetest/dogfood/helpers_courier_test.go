// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCourierMessagesAsksForTheRecipientAndDecodesTheList(t *testing.T) {
	var asked string
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path + "?recipient=" + r.URL.Query().Get("recipient")
		_, _ = w.Write([]byte(`[{"template_type":"verification_code_valid","status":"sent","recipient":"a+b@resend.dev","send_count":1}]`))
	}))
	defer admin.Close()

	messages, err := CourierMessages(context.Background(), admin.URL, "a+b@resend.dev")
	if err != nil {
		t.Fatalf("CourierMessages: %v", err)
	}
	if asked != "/admin/courier/messages?recipient=a+b@resend.dev" {
		t.Fatalf("asked %q; want the courier list filtered by the recipient, with its plus sign intact", asked)
	}
	if len(messages) != 1 || messages[0].TemplateType != "verification_code_valid" || messages[0].Status != "sent" || messages[0].SendCount != 1 {
		t.Fatalf("messages = %+v; want the one sent verification message", messages)
	}
}

func TestCourierMessagesReportsAnAnswerThatIsNotAList(t *testing.T) {
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"down"}`))
	}))
	defer admin.Close()

	if _, err := CourierMessages(context.Background(), admin.URL, "a@resend.dev"); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("error = %v; want one that names HTTP 500", err)
	}
}

func TestSinkAddressIsUniqueAndGoesToTheResendSink(t *testing.T) {
	at := time.Unix(1795693010, 42)
	address := SinkAddress("signup", at)
	if address != "delivered+signup-1795693010000000042@resend.dev" {
		t.Fatalf("SinkAddress = %q", address)
	}
	if SinkAddress("signup", at.Add(time.Nanosecond)) == address {
		t.Fatal("two instants gave the same address")
	}
}

// loop-console takes at most 5 registrations a minute per client address and answers the
// sixth with 429 before the flow reaches Kratos. Register waits out the window the answer
// names and sends the same flow again.
func TestRegisterWaitsOutTheRegistrationRateLimit(t *testing.T) {
	var server *httptest.Server
	posts := 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprintf(w, `{"ui":{"action":%q,"nodes":[{"attributes":{"name":"csrf_token","value":"the-token"}}]}}`, server.URL+"/self-service/registration?flow=the-flow")
			return
		}
		posts++
		if posts == 1 {
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10))
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":"RATE_LIMITED"}`))
			return
		}
		_, _ = w.Write([]byte(`{"identity":{"id":"the-identity"}}`))
	}))
	defer server.Close()
	env := Env{AuthBaseURL: server.URL, CloudBaseURL: server.URL, AppBaseURL: server.URL}

	_, answer, err := Register(context.Background(), env, "someone@example.test", "the-password")

	if err != nil {
		t.Fatal(err)
	}
	if answer.Status != http.StatusOK || posts != 2 {
		t.Fatalf("got status %d after %d posts; want 200 after waiting out one 429", answer.Status, posts)
	}
}

// A limiter that never lets the registration through ends in its 429 once the context ends.
func TestRegisterGivesUpWhenTheContextEnds(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprintf(w, `{"ui":{"action":%q,"nodes":[]}}`, server.URL+"/self-service/registration?flow=the-flow")
			return
		}
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	env := Env{AuthBaseURL: server.URL, CloudBaseURL: server.URL, AppBaseURL: server.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, answer, err := Register(ctx, env, "someone@example.test", "the-password")

	if err == nil && answer.Status != http.StatusTooManyRequests {
		t.Fatalf("got status %d and no error; want the 429 or the context's error", answer.Status)
	}
}
