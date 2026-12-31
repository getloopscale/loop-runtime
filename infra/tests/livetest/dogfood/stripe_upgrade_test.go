// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

var fakeStripeAccount = stripeAccount{APIKey: "sk_test_fake", WebhookSecret: "whsec_fake", PricePro: "price_pro"}

// fakeBilling is a console and a Stripe that answer the upgrade's calls as the real ones do.
// subscriptionStatus is what Stripe says of the subscription it creates; proAfter is how many
// reads of the engine's plan answer starter once the signed event arrived.
type fakeBilling struct {
	t                  *testing.T
	subscriptionStatus string
	proAfter           int

	mu      sync.Mutex
	event   map[string]any
	reads   int
	calls   []string
	cloud   *httptest.Server
	stripe  *httptest.Server
	deleted []string
}

func newFakeBilling(t *testing.T, subscriptionStatus string, proAfter int) *fakeBilling {
	f := &fakeBilling{t: t, subscriptionStatus: subscriptionStatus, proAfter: proAfter}
	f.stripe = httptest.NewServer(http.HandlerFunc(f.serveStripe))
	f.cloud = httptest.NewServer(http.HandlerFunc(f.serveCloud))
	t.Cleanup(f.stripe.Close)
	t.Cleanup(f.cloud.Close)
	return f
}

func (f *fakeBilling) serveStripe(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key, _, _ := r.BasicAuth(); key != fakeStripeAccount.APIKey {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Invalid API Key"}}`))
		return
	}
	_ = r.ParseForm()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	switch r.Method + " " + r.URL.Path {
	case "GET /checkout/sessions/cs_test_abc123":
		_, _ = w.Write([]byte(`{"id":"cs_test_abc123","customer":"cus_1","livemode":false,"mode":"subscription","status":"open"}`))
	case "POST /payment_methods/pm_card_visa/attach":
		if r.PostForm.Get("customer") != "cus_1" {
			http.Error(w, `{"error":{"message":"no customer"}}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":"pm_1"}`))
	case "GET /customers/cus_1/payment_methods":
		_, _ = w.Write([]byte(`{"data":[{"id":"pm_1"}]}`))
	case "POST /customers/cus_1":
		if r.PostForm.Get("invoice_settings[default_payment_method]") != "pm_1" {
			http.Error(w, `{"error":{"message":"no default"}}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":"cus_1"}`))
	case "POST /subscriptions":
		if r.PostForm.Get("customer") != "cus_1" || r.PostForm.Get("items[0][price]") != "price_pro" {
			http.Error(w, `{"error":{"message":"wrong subscription"}}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":"sub_1","status":"` + f.subscriptionStatus + `"}`))
	case "DELETE /customers/cus_1":
		f.deleted = append(f.deleted, "cus_1")
		_, _ = w.Write([]byte(`{"id":"cus_1","deleted":true}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"no such route"}}`))
	}
}

func (f *fakeBilling) serveCloud(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "POST /v1/billing/checkout":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["plan"] != "pro" || r.Header.Get("Authorization") != "Bearer token-1" {
			http.Error(w, `{"error":"bad checkout"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"url":"https://checkout.stripe.com/c/pay/cs_test_abc123#fid"}`))
	case "POST /v1/webhooks/stripe":
		raw, _ := io.ReadAll(r.Body)
		header := r.Header.Get("Stripe-Signature")
		timestamp := strings.TrimPrefix(strings.Split(header, ",")[0], "t=")
		var seconds int64
		_ = json.Unmarshal([]byte(timestamp), &seconds)
		if header != signStripeEvent(raw, fakeStripeAccount.WebhookSecret, time.Unix(seconds, 0)) {
			http.Error(w, `{"code":"INVALID_SIGNATURE"}`, http.StatusBadRequest)
			return
		}
		_ = json.Unmarshal(raw, &f.event)
		_, _ = w.Write([]byte(`{"received":true}`))
	case "GET /engine/api/v1/billing":
		plan := "starter"
		if f.event != nil {
			f.reads++
			if f.reads > f.proAfter {
				plan = "pro"
			}
		}
		_, _ = w.Write([]byte(`{"plan":"` + plan + `"}`))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeBilling) upgrade(timeout time.Duration) (ProUpgrade, error) {
	env := Env{CloudBaseURL: f.cloud.URL, HTTPClient: f.cloud.Client()}
	stripe := StripeTestMode{Account: fakeStripeAccount, BaseURL: f.stripe.URL, Client: f.stripe.Client()}
	return UpgradeTeamToPro(context.Background(), env, "token-1", stripe, timeout, 5*time.Millisecond)
}

func TestUpgradeTeamToProPaysTheCheckoutAndWaitsForTheEngineToEnforcePro(t *testing.T) {
	f := newFakeBilling(t, "active", 2)

	got, err := f.upgrade(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got != (ProUpgrade{CustomerID: "cus_1", SubscriptionID: "sub_1"}) {
		t.Fatalf("got %+v", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	object, _ := f.event["data"].(map[string]any)["object"].(map[string]any)
	if f.event["type"] != "checkout.session.completed" || f.event["livemode"] != false ||
		object["id"] != "cs_test_abc123" || object["customer"] != "cus_1" || object["subscription"] != "sub_1" ||
		object["payment_status"] != "paid" {
		t.Fatalf("the console got the event %v", f.event)
	}
	if id, _ := f.event["id"].(string); !strings.HasPrefix(id, "evt_journey_") {
		t.Fatalf("event id %q", f.event["id"])
	}
	if f.reads <= f.proAfter {
		t.Fatalf("returned after %d reads of the plan, before the engine enforced Pro", f.reads)
	}
}

// A subscription Stripe did not activate is no upgrade: the console would never be told.
func TestUpgradeTeamToProFailsWhenTheCardDidNotPay(t *testing.T) {
	f := newFakeBilling(t, "incomplete", 0)
	got, err := f.upgrade(time.Second)
	if err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("got %v, want an error naming the subscription's status", err)
	}
	if got.CustomerID != "cus_1" {
		t.Fatalf("the customer the checkout created was not returned for deletion: %+v", got)
	}
	if f.event != nil {
		t.Fatalf("an event was sent for a subscription that did not pay: %v", f.event)
	}
}

func TestUpgradeTeamToProFailsWhenTheEngineNeverEnforcesPro(t *testing.T) {
	f := newFakeBilling(t, "active", 1<<30)
	started := time.Now()
	_, err := f.upgrade(50 * time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "starter") {
		t.Fatalf("got %v, want an error naming the plan the engine kept", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("gave up after %s, far past its 50ms", elapsed)
	}
}

func TestStripeTestModeNamesStripesErrorAndNeverTheKey(t *testing.T) {
	f := newFakeBilling(t, "active", 0)
	stripe := StripeTestMode{Account: stripeAccount{APIKey: "sk_test_wrong"}, BaseURL: f.stripe.URL, Client: f.stripe.Client()}
	_, err := stripe.Call(context.Background(), http.MethodGet, "/customers/cus_1", nil)
	if err == nil || !strings.Contains(err.Error(), "Invalid API Key") || strings.Contains(err.Error(), "sk_test_wrong") {
		t.Fatalf("got %v", err)
	}

	stripe.Account = fakeStripeAccount
	if err := stripe.DeleteCustomer(context.Background(), "cus_1"); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 1 {
		t.Fatalf("deleted %v", f.deleted)
	}
}
