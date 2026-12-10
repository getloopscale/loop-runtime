// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

package dogfood

import (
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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// StripeFileEnv names the JSON file with the Stripe test-mode account staging's console
// runs with: api-key (sk_test_...), webhook-secret and price-pro. The journey reads it to
// pay the way a customer's card would and to sign the event Stripe sends when a checkout
// completes. On staging it is /etc/loop-runtime-staging/stripe.json.
const StripeFileEnv = "LOOP_RUNTIME_DOGFOOD_STRIPE_FILE" // #nosec G101 -- the name of a variable, not a credential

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

// Billing as a new customer meets it: a fresh account starts on Hobby, asks the console for
// a Stripe checkout to upgrade to Pro, pays, and the team is on Pro; it opens the customer
// portal, lists its invoices, and cancels, which brings the team back to Hobby.
//
// Stripe's hosted checkout page has no API, so the payment is made the way the page makes
// it: the test card pm_card_visa is attached to the customer the checkout was opened for
// and a Pro subscription is created for it in test mode. Stripe then delivers its own
// subscription and invoice events to the console's webhook endpoint, which is registered
// in the test account, and those set the plan. The checkout.session.completed event that
// the page would have caused is sent by the journey, signed with the endpoint's secret,
// for the session the console created; a copy with a changed body is refused.
//
// The account the journey signs up stays until the nightly rebuild. Its Stripe customer is
// deleted at the end, which cancels any subscription left behind.
var _ = Describe("J-13 Billing: checkout, webhook, portal and invoices", Label("live", "dogfood", "j13", "billing"), Ordered, func() {
	var (
		ctx          context.Context
		cancel       context.CancelFunc
		env          Env
		stripe       stripeAccount
		token        string
		sessionID    string
		customerID   string
		subscription string
		stripeHTTP   = &http.Client{Timeout: 30 * time.Second}
	)

	// stripeAPI calls the Stripe API in test mode and decodes the answer.
	stripeAPI := func(method, path string, form url.Values) map[string]any {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequestWithContext(ctx, method, "https://api.stripe.com/v1"+path, body)
		Expect(err).ToNot(HaveOccurred())
		req.SetBasicAuth(stripe.APIKey, "")
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp, err := stripeHTTP.Do(req)
		Expect(err).ToNot(HaveOccurred(), "Stripe %s %s", method, path)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		Expect(resp.StatusCode).To(Equal(http.StatusOK), "Stripe %s %s: %v", method, path, out["error"])
		return out
	}

	// billing reads the plan the console shows and the plan the engine enforces.
	billing := func(g Gomega) (string, string, map[string]any) {
		status, console, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/v1/billing", token, nil)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(status).To(Equal(http.StatusOK), "GET /v1/billing")
		status, engine, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/engine/api/v1/billing", token, nil)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(status).To(Equal(http.StatusOK), "GET /engine/api/v1/billing")
		consolePlan, _ := console["plan"].(string)
		enginePlan, _ := engine["plan"].(string)
		return consolePlan, enginePlan, console
	}

	// webhook posts a Stripe event to the console's webhook endpoint.
	webhook := func(payload []byte, signature string) (int, string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.CloudBaseURL+"/v1/webhooks/stripe", strings.NewReader(string(payload)))
		Expect(err).ToNot(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Stripe-Signature", signature)
		resp, err := env.HTTPClient.Do(req)
		Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return resp.StatusCode, string(raw)
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		var err error
		stripe, err = loadStripeAccount()
		Expect(err).ToNot(HaveOccurred())

		password, err := NewPassword()
		Expect(err).ToNot(HaveOccurred())
		browser, answer, err := SignUp(ctx, env, SinkAddress("billing", time.Now()), password)
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.Status).To(Equal(http.StatusOK), "registration: %s", answer.Body)
		exchanged, err := browser.Do(ctx, http.MethodPost, env.CloudBaseURL+"/v1/auth/session/token", "application/json", map[string]any{}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(exchanged.Status).To(Equal(http.StatusOK), "the session of the new account was not exchanged for a token")
		token, _ = exchanged.JSON()["access_token"].(string)
		Expect(token).ToNot(BeEmpty())
	})

	AfterAll(func() {
		defer cancel()
		if customerID == "" {
			return
		}
		// Deleting the customer cancels its subscriptions; it runs on a context of its own
		// so that a journey that ran out of time still cleans up.
		cleanup, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		req, err := http.NewRequestWithContext(cleanup, http.MethodDelete, "https://api.stripe.com/v1/customers/"+customerID, nil)
		Expect(err).ToNot(HaveOccurred())
		req.SetBasicAuth(stripe.APIKey, "")
		resp, err := stripeHTTP.Do(req)
		Expect(err).ToNot(HaveOccurred(), "delete the Stripe customer %s", customerID)
		resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusOK), "delete the Stripe customer %s", customerID)
	})

	It("starts a new account on Hobby in the console and on starter in the engine", func() {
		consolePlan, enginePlan, _ := billing(Default)
		Expect(consolePlan).To(Equal("Hobby"))
		Expect(enginePlan).To(Equal("starter"))
	})

	It("opens a Stripe test-mode checkout for Pro, for a customer of the account", func() {
		status, body, err := CurlJSON(ctx, env, http.MethodPost, env.CloudBaseURL+"/v1/billing/checkout", token, []byte(`{"plan":"pro"}`))
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK), "POST /v1/billing/checkout: %v", body)
		checkoutURL, _ := body["url"].(string)
		Expect(checkoutURL).To(HavePrefix("https://checkout.stripe.com/"))
		sessionID = regexp.MustCompile(`cs_test_[A-Za-z0-9]+`).FindString(checkoutURL)
		Expect(sessionID).ToNot(BeEmpty(), "the checkout URL names no test-mode session")

		session := stripeAPI(http.MethodGet, "/checkout/sessions/"+sessionID+"?expand[]=line_items", nil)
		Expect(session["livemode"]).To(BeFalse())
		Expect(session["mode"]).To(Equal("subscription"))
		Expect(session["status"]).To(Equal("open"))
		customerID, _ = session["customer"].(string)
		Expect(customerID).To(HavePrefix("cus_"))
		items, _ := session["line_items"].(map[string]any)["data"].([]any)
		Expect(items).To(HaveLen(1))
		price, _ := items[0].(map[string]any)["price"].(map[string]any)
		Expect(price["id"]).To(Equal(stripe.PricePro), "the checkout does not sell the Pro price")

		customer := stripeAPI(http.MethodGet, "/customers/"+customerID, nil)
		metadata, _ := customer["metadata"].(map[string]any)
		Expect(metadata["account_id"]).To(HavePrefix("acct-"), "the Stripe customer names no account")
	})

	It("puts the team on Pro once the payment goes through and the checkout completes", func() {
		Expect(customerID).ToNot(BeEmpty(), "no checkout was opened")
		stripeAPI(http.MethodPost, "/payment_methods/pm_card_visa/attach", url.Values{"customer": {customerID}})
		// The test card attached above has an id of its own; it becomes the default.
		methods := stripeAPI(http.MethodGet, "/customers/"+customerID+"/payment_methods?type=card", nil)
		cards, _ := methods["data"].([]any)
		Expect(cards).To(HaveLen(1))
		cardID, _ := cards[0].(map[string]any)["id"].(string)
		stripeAPI(http.MethodPost, "/customers/"+customerID, url.Values{"invoice_settings[default_payment_method]": {cardID}})
		created := stripeAPI(http.MethodPost, "/subscriptions", url.Values{
			"customer":        {customerID},
			"items[0][price]": {stripe.PricePro},
		})
		subscription, _ = created["id"].(string)
		Expect(subscription).To(HavePrefix("sub_"))
		Expect(created["status"]).To(Equal("active"), "the test card did not pay the first invoice")

		nonce := make([]byte, 8)
		_, err := rand.Read(nonce)
		Expect(err).ToNot(HaveOccurred())
		event, err := json.Marshal(map[string]any{
			"id":       "evt_journey_" + hex.EncodeToString(nonce),
			"object":   "event",
			"type":     "checkout.session.completed",
			"livemode": false,
			"created":  time.Now().Unix(),
			"data": map[string]any{"object": map[string]any{
				"id":             sessionID,
				"object":         "checkout.session",
				"customer":       customerID,
				"subscription":   subscription,
				"mode":           "subscription",
				"status":         "complete",
				"payment_status": "paid",
				"livemode":       false,
			}},
		})
		Expect(err).ToNot(HaveOccurred())
		signature := signStripeEvent(event, stripe.WebhookSecret, time.Now())

		// A body changed after signing is refused, so only Stripe's events count.
		tampered := []byte(strings.Replace(string(event), customerID, "cus_journeyforged", 1))
		status, answer := webhook(tampered, signature)
		Expect(status).To(Equal(http.StatusBadRequest), "a tampered event: %s", answer)
		Expect(answer).To(ContainSubstring("INVALID_SIGNATURE"))

		status, answer = webhook(event, signature)
		Expect(status).To(Equal(http.StatusOK), "checkout.session.completed: %s", answer)
		Expect(answer).To(ContainSubstring(`"received":true`))

		// Stripe delivers the subscription events on its own schedule.
		Eventually(func(g Gomega) {
			consolePlan, enginePlan, body := billing(g)
			g.Expect(consolePlan).To(Equal("Pro"))
			g.Expect(enginePlan).To(Equal("pro"))
			g.Expect(body["subscription_id"]).To(Equal(subscription))
			price, _ := body["plan_price"].(map[string]any)
			g.Expect(price).To(HaveKeyWithValue("amount_minor", BeNumerically(">", 0)))
		}).WithContext(ctx).WithTimeout(2*time.Minute).WithPolling(5*time.Second).Should(Succeed(),
			"the team did not reach Pro after the payment")
	})

	It("opens the Stripe customer portal for the account", func() {
		status, body, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/v1/billing/portal", token, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK), "GET /v1/billing/portal: %v", body)
		Expect(body["url"]).To(HavePrefix("https://billing.stripe.com/"))
	})

	It("lists the paid invoice of the Pro subscription", func() {
		Eventually(func(g Gomega) {
			status, body, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/v1/billing/invoices", token, nil)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(status).To(Equal(http.StatusOK), "GET /v1/billing/invoices: %v", body)
			invoices, _ := body["invoices"].([]any)
			g.Expect(invoices).To(HaveLen(1))
			invoice, _ := invoices[0].(map[string]any)
			g.Expect(invoice["status"]).To(Equal("paid"))
			g.Expect(invoice["amount_minor"]).To(BeNumerically(">", 0))
			g.Expect(invoice["currency"]).To(Equal("USD"))
			g.Expect(invoice["hosted_invoice_url"]).To(HavePrefix("https://invoice.stripe.com/"))
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	})

	It("brings the team back to Hobby when the subscription is cancelled", func() {
		Expect(subscription).ToNot(BeEmpty(), "no subscription was created")
		stripeAPI(http.MethodDelete, "/subscriptions/"+subscription, nil)
		Eventually(func(g Gomega) {
			consolePlan, enginePlan, _ := billing(g)
			g.Expect(consolePlan).To(Equal("Hobby"))
			g.Expect(enginePlan).To(Equal("starter"))
		}).WithContext(ctx).WithTimeout(2*time.Minute).WithPolling(5*time.Second).Should(Succeed(),
			"the team kept Pro after the subscription was cancelled")
	})
})
