// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// A team reaches Pro the way a customer's does: the console opens a Stripe checkout, the test
// card pays a Pro subscription in test mode, and the signed checkout.session.completed event
// reaches the console's webhook. J-13 checks each of these steps; other journeys that need Pro
// call UpgradeTeamToPro.

// StripeFileEnv names the JSON file with the Stripe test-mode account staging's console
// runs with: api-key (sk_test_...), webhook-secret and price-pro. The journeys read it to
// pay the way a customer's card would and to sign the event Stripe sends when a checkout
// completes. On staging it is /etc/loop-runtime-staging/stripe.json.
const StripeFileEnv = "LOOP_RUNTIME_DOGFOOD_STRIPE_FILE" // #nosec G101 -- the name of a variable, not a credential

// checkoutSession finds the test-mode session in a checkout URL.
var checkoutSession = regexp.MustCompile(`cs_test_[A-Za-z0-9]+`)

// stripeAPIBase is Stripe's API.
const stripeAPIBase = "https://api.stripe.com/v1"

// stripeAccount is the test-mode account of StripeFileEnv.
type stripeAccount struct {
	APIKey        string `json:"api-key"`
	WebhookSecret string `json:"webhook-secret"`
	PricePro      string `json:"price-pro"`
}

func loadStripeAccount() (stripeAccount, error) {
	path := os.Getenv(StripeFileEnv)
	if path == "" {
		return stripeAccount{}, fmt.Errorf("%s is not set: the billing journey needs the Stripe test-mode account of the console", StripeFileEnv)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the operator's environment
	if err != nil {
		return stripeAccount{}, fmt.Errorf("read the Stripe account file: %w", err)
	}
	var account stripeAccount
	if err := json.Unmarshal(raw, &account); err != nil {
		return stripeAccount{}, fmt.Errorf("decode the Stripe account file %s: %w", path, err)
	}
	// The journey pays and cancels subscriptions: it must never run against live mode.
	if !strings.HasPrefix(account.APIKey, "sk_test_") {
		return stripeAccount{}, fmt.Errorf("the Stripe key in %s is not a test-mode key (sk_test_)", path)
	}
	if !strings.HasPrefix(account.WebhookSecret, "whsec_") || !strings.HasPrefix(account.PricePro, "price_") {
		return stripeAccount{}, fmt.Errorf("the Stripe account file %s lacks webhook-secret or price-pro", path)
	}
	return account, nil
}

// signStripeEvent is the Stripe-Signature header Stripe would send with payload: an
// HMAC-SHA256 of "<timestamp>.<payload>" under the endpoint's signing secret.
func signStripeEvent(payload []byte, secret string, at time.Time) string {
	timestamp := fmt.Sprintf("%d", at.Unix())
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "." + string(payload)))
	return "t=" + timestamp + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// StripeTestMode calls the Stripe API in test mode with the console's account.
type StripeTestMode struct {
	Account stripeAccount
	BaseURL string
	Client  *http.Client
}

// NewStripeTestMode is the Stripe API for account, each call given 30 seconds.
func NewStripeTestMode(account stripeAccount) StripeTestMode {
	return StripeTestMode{Account: account, BaseURL: stripeAPIBase, Client: &http.Client{Timeout: 30 * time.Second}}
}

// Call sends one request to Stripe and decodes its answer. Anything but 200 is an error that
// names Stripe's own error, never the key.
func (s StripeTestMode) Call(ctx context.Context, method, path string, form url.Values) (map[string]any, error) {
	var payload io.Reader
	if form != nil {
		payload = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, s.BaseURL+path, payload)
	if err != nil {
		return nil, fmt.Errorf("build Stripe %s %s: %w", method, path, err)
	}
	req.SetBasicAuth(s.Account.APIKey, "")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Stripe %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("Stripe %s %s: read the answer: %w", method, path, err)
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Stripe %s %s answered HTTP %d: %v", method, path, resp.StatusCode, out["error"])
	}
	return out, nil
}

// ProCheckout is the checkout the console opened for Pro.
type ProCheckout struct {
	URL       string
	SessionID string
}

// OpenProCheckout asks the console for a Stripe checkout of Pro for the token's team.
func OpenProCheckout(ctx context.Context, env Env, token string) (ProCheckout, error) {
	status, body, err := CurlJSON(ctx, env, http.MethodPost, env.CloudBaseURL+"/v1/billing/checkout", token, []byte(`{"plan":"pro"}`))
	if err != nil {
		return ProCheckout{}, err
	}
	if status != http.StatusOK {
		return ProCheckout{}, fmt.Errorf("POST /v1/billing/checkout answered HTTP %d: %v", status, body)
	}
	checkoutURL, _ := body["url"].(string)
	return ProCheckout{URL: checkoutURL, SessionID: checkoutSession.FindString(checkoutURL)}, nil
}

// PayPro attaches the test card to customer, makes it the default and subscribes the customer
// to Pro. It returns the subscription once Stripe reports it active.
func (s StripeTestMode) PayPro(ctx context.Context, customerID string) (string, error) {
	if _, err := s.Call(ctx, http.MethodPost, "/payment_methods/pm_card_visa/attach", url.Values{"customer": {customerID}}); err != nil {
		return "", err
	}
	// The test card attached above has an id of its own; it becomes the default.
	methods, err := s.Call(ctx, http.MethodGet, "/customers/"+url.PathEscape(customerID)+"/payment_methods?type=card", nil)
	if err != nil {
		return "", err
	}
	cards, _ := methods["data"].([]any)
	if len(cards) != 1 {
		return "", fmt.Errorf("the Stripe customer %s has %d cards, want the one test card", customerID, len(cards))
	}
	cardID, _ := cards[0].(map[string]any)["id"].(string)
	if _, err := s.Call(ctx, http.MethodPost, "/customers/"+url.PathEscape(customerID), url.Values{"invoice_settings[default_payment_method]": {cardID}}); err != nil {
		return "", err
	}
	created, err := s.Call(ctx, http.MethodPost, "/subscriptions", url.Values{
		"customer":        {customerID},
		"items[0][price]": {s.Account.PricePro},
	})
	if err != nil {
		return "", err
	}
	id, _ := created["id"].(string)
	if status, _ := created["status"].(string); status != "active" {
		return id, fmt.Errorf("the Pro subscription %s of %s is %q, not active: the test card did not pay the first invoice", id, customerID, status)
	}
	return id, nil
}

// CheckoutCompletedEvent is the checkout.session.completed event Stripe sends once the page
// was paid, with id as its event id.
func CheckoutCompletedEvent(id, sessionID, customerID, subscriptionID string, at time.Time) ([]byte, error) {
	return json.Marshal(map[string]any{
		"id":       id,
		"object":   "event",
		"type":     "checkout.session.completed",
		"livemode": false,
		"created":  at.Unix(),
		"data": map[string]any{"object": map[string]any{
			"id":             sessionID,
			"object":         "checkout.session",
			"customer":       customerID,
			"subscription":   subscriptionID,
			"mode":           "subscription",
			"status":         "complete",
			"payment_status": "paid",
			"livemode":       false,
		}},
	})
}

// PostStripeEvent posts payload, with signature, to the console's Stripe webhook, and returns
// the status and the body it answered.
func PostStripeEvent(ctx context.Context, env Env, payload []byte, signature string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.CloudBaseURL+"/v1/webhooks/stripe", bytes.NewReader(payload))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", signature)
	resp, err := env.HTTPClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("POST /v1/webhooks/stripe: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return resp.StatusCode, "", fmt.Errorf("POST /v1/webhooks/stripe: read the answer: %w", err)
	}
	return resp.StatusCode, string(raw), nil
}

// EnginePlan is the plan the engine enforces for the token's team.
func EnginePlan(ctx context.Context, env Env, token string) (string, error) {
	status, body, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/engine/api/v1/billing", token, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("GET /engine/api/v1/billing answered HTTP %d", status)
	}
	plan, _ := body["plan"].(string)
	return plan, nil
}

// ProUpgrade is what UpgradeTeamToPro created in Stripe, for the journey to delete at its end.
type ProUpgrade struct {
	CustomerID     string
	SubscriptionID string
}

// UpgradeTeamToPro moves the token's team to Pro through the console's checkout and waits, at
// most timeout, until the engine enforces Pro. The customer it returns is created even when it
// fails later, so the caller deletes it whatever happened.
func UpgradeTeamToPro(ctx context.Context, env Env, token string, stripe StripeTestMode, timeout, interval time.Duration) (ProUpgrade, error) {
	var upgrade ProUpgrade
	checkout, err := OpenProCheckout(ctx, env, token)
	if err != nil {
		return upgrade, err
	}
	if checkout.SessionID == "" {
		return upgrade, fmt.Errorf("the checkout URL %q names no test-mode session", checkout.URL)
	}
	session, err := stripe.Call(ctx, http.MethodGet, "/checkout/sessions/"+url.PathEscape(checkout.SessionID), nil)
	if err != nil {
		return upgrade, err
	}
	upgrade.CustomerID, _ = session["customer"].(string)
	if upgrade.CustomerID == "" {
		return upgrade, fmt.Errorf("the checkout session %s names no customer", checkout.SessionID)
	}
	upgrade.SubscriptionID, err = stripe.PayPro(ctx, upgrade.CustomerID)
	if err != nil {
		return upgrade, err
	}
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return upgrade, err
	}
	event, err := CheckoutCompletedEvent("evt_journey_"+hex.EncodeToString(nonce), checkout.SessionID, upgrade.CustomerID, upgrade.SubscriptionID, time.Now())
	if err != nil {
		return upgrade, err
	}
	status, answer, err := PostStripeEvent(ctx, env, event, signStripeEvent(event, stripe.Account.WebhookSecret, time.Now()))
	if err != nil {
		return upgrade, err
	}
	if status != http.StatusOK {
		return upgrade, fmt.Errorf("the console answered checkout.session.completed with HTTP %d: %s", status, truncate(answer, 300))
	}
	err = WaitFor(ctx, "the engine enforces Pro for the team", timeout, interval, func(ctx context.Context) (bool, string) {
		plan, err := EnginePlan(ctx, env, token)
		if err != nil {
			return false, err.Error()
		}
		return plan == "pro", "the engine enforces " + plan
	})
	return upgrade, err
}

// DeleteCustomer deletes a Stripe customer, which cancels its subscriptions.
func (s StripeTestMode) DeleteCustomer(ctx context.Context, customerID string) error {
	_, err := s.Call(ctx, http.MethodDelete, "/customers/"+url.PathEscape(customerID), nil)
	return err
}
