// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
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
	return nil, nil
}

// ProCheckout is the checkout the console opened for Pro.
type ProCheckout struct {
	URL       string
	SessionID string
}

// OpenProCheckout asks the console for a Stripe checkout of Pro for the token's team.
func OpenProCheckout(ctx context.Context, env Env, token string) (ProCheckout, error) {
	return ProCheckout{}, nil
}

// PayPro attaches the test card to customer, makes it the default and subscribes the customer
// to Pro. It returns the subscription once Stripe reports it active.
func (s StripeTestMode) PayPro(ctx context.Context, customerID string) (string, error) {
	return "", nil
}

// CheckoutCompletedEvent is the checkout.session.completed event Stripe sends once the page
// was paid, with id as its event id.
func CheckoutCompletedEvent(id, sessionID, customerID, subscriptionID string, at time.Time) ([]byte, error) {
	return nil, nil
}

// PostStripeEvent posts payload, with signature, to the console's Stripe webhook, and returns
// the status and the body it answered.
func PostStripeEvent(ctx context.Context, env Env, payload []byte, signature string) (int, string, error) {
	return 0, "", nil
}

// EnginePlan is the plan the engine enforces for the token's team.
func EnginePlan(ctx context.Context, env Env, token string) (string, error) {
	return "", nil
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
	return ProUpgrade{}, nil
}

// DeleteCustomer deletes a Stripe customer, which cancels its subscriptions.
func (s StripeTestMode) DeleteCustomer(ctx context.Context, customerID string) error {
	_, err := s.Call(ctx, http.MethodDelete, "/customers/"+url.PathEscape(customerID), nil)
	return err
}
