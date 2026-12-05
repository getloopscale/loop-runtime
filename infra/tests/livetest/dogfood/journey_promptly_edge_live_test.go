// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

package dogfood

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Prompts on the app host. loopprompt ran on staging while /v1/promptly/* answered 404, as if
// the product did not exist (getloopscale/loop-console#314). This journey acts as a customer's
// agent would: without a key the console's forward-auth refuses the call, and with an API key
// minted on the console the call reaches loopprompt, which serves its API without /v1.
var _ = Describe("Prompts on the app host", Label("live", "dogfood", "promptly-edge"), Ordered, func() {
	var (
		ctx     context.Context
		cancel  context.CancelFunc
		env     Env
		browser *Browser
		keyID   string
		secret  string
		client  = &http.Client{Timeout: 30 * time.Second}
	)

	// promptly sends a GET to the public /v1/promptly route, with the key when one is given.
	promptly := func(path, key string) (int, string, []byte) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.AppBaseURL+"/v1/promptly"+path, nil)
		Expect(err).ToNot(HaveOccurred())
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred(), "GET /v1/promptly%s", path)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, resp.Header.Get("Content-Type"), raw
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Minute)
		env = DefaultEnv()
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		res, err := browser.Do(ctx, "POST", env.AppBaseURL+"/v1/api-keys", "application/json", map[string]any{
			"name":   "validate-promptly-edge",
			"scopes": []string{"promptly:read"},
		}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "minting the journey's key: %s", string(res.Body))
		keyID, _ = res.JSON()["id"].(string)
		secret, _ = res.JSON()["secret"].(string)
		Expect(secret).ToNot(BeEmpty(), "the minted key carries no secret")
	})

	AfterAll(func() {
		defer cancel()
		if keyID != "" {
			res, err := browser.Do(ctx, "DELETE", env.AppBaseURL+"/v1/api-keys/"+keyID, "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(BeElementOf(200, 204), "revoking the journey's key")
		}
	})

	It("refuses a call without a key at the console, before loopprompt", func() {
		status, contentType, raw := promptly("/prompts", "")
		Expect(status).To(Equal(401), "GET /v1/promptly/prompts without a key: %s (404 means the route is missing)", string(raw))
		Expect(contentType).To(HavePrefix("application/json"))
		var body map[string]any
		Expect(json.Unmarshal(raw, &body)).To(Succeed())
		Expect(body["code"]).To(Equal("UNAUTHORIZED"))
	})

	It("lists the workspace's prompts with a key minted on the console", func() {
		status, contentType, raw := promptly("/prompts", secret)
		Expect(status).To(Equal(200), "GET /v1/promptly/prompts with the key: %s", string(raw))
		Expect(contentType).To(HavePrefix("application/json"))
		Expect(json.Valid(raw)).To(BeTrue(), "loopprompt answered a body that is not JSON: %s", string(raw))
	})
})
