// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

package dogfood

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The model-backed half of Observability: the trace copilot (Ask) and experiment runs. Both
// call the provider looptrace is configured with (LOOPTRACE_JUDGE_*); without it looptrace
// answers 503 COPILOT_DISABLED and RUN_DISABLED, which the rest of the journeys never notice.
//
// Every deploy pays for this journey, so it makes exactly two model calls on a one-span
// trace: one Ask and one experiment run over a dataset of that single trace. It acts as a
// customer would: an API key minted on the console with the validation identity's session,
// the trace sent to the public /v1/lens route, and the key revoked at the end.
var _ = Describe("Observability model calls", Label("live", "dogfood", "lens-judge"), Ordered, func() {
	var (
		ctx     context.Context
		cancel  context.CancelFunc
		env     Env
		browser *Browser
		keyID   string
		secret  string
		traceID string
		dataset string
		client  = &http.Client{Timeout: 90 * time.Second}
	)

	// lens sends a request to the public /v1/lens route with the minted key.
	lens := func(method, path string, payload any) (int, map[string]any) {
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			Expect(err).ToNot(HaveOccurred())
			body = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, env.AppBaseURL+"/v1/lens"+path, body)
		Expect(err).ToNot(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred(), "%s /v1/lens%s", method, path)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 4*time.Minute)
		env = DefaultEnv()
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		res, err := browser.Do(ctx, "POST", env.AppBaseURL+"/v1/api-keys", "application/json", map[string]any{
			"name":   "validate-lens-judge",
			"scopes": []string{"observability:read", "observability:write", "observability:delete"},
		}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "minting the journey's key: %s", string(res.Body))
		keyID, _ = res.JSON()["id"].(string)
		secret, _ = res.JSON()["secret"].(string)
		Expect(secret).ToNot(BeEmpty(), "the minted key carries no secret")

		raw := make([]byte, 16)
		_, err = rand.Read(raw)
		Expect(err).ToNot(HaveOccurred())
		traceID = hex.EncodeToString(raw)
	})

	AfterAll(func() {
		defer cancel()
		if dataset != "" {
			status, _ := lens("DELETE", "/datasets/"+dataset, nil)
			Expect(status).To(BeElementOf(200, 204), "deleting the journey's dataset")
		}
		if keyID != "" {
			res, err := browser.Do(ctx, "DELETE", env.AppBaseURL+"/v1/api-keys/"+keyID, "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(BeElementOf(200, 204), "revoking the journey's key")
		}
	})

	It("stores a one-span trace sent with the key", func() {
		now := time.Now().UnixNano()
		attr := func(k, v string) map[string]any {
			return map[string]any{"key": k, "value": map[string]any{"stringValue": v}}
		}
		status, out := lens("POST", "/traces", map[string]any{"resourceSpans": []any{map[string]any{
			"resource": map[string]any{"attributes": []any{attr("service.name", "validate-lens-judge")}},
			"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "validate"}, "spans": []any{map[string]any{
				"traceId": traceID, "spanId": traceID[:16], "name": "chat gpt-4o-mini", "kind": 3,
				"startTimeUnixNano": fmt.Sprint(now - 2_000_000_000), "endTimeUnixNano": fmt.Sprint(now - 1_000_000_000),
				"attributes": []any{
					attr("gen_ai.system", "openai"), attr("gen_ai.request.model", "gpt-4o-mini"),
					attr("input.value", "Reply with the single word: pong"), attr("output.value", "pong"),
				},
				"status": map[string]any{"code": 1},
			}}}},
		}}})
		Expect(status).To(Equal(200), "OTLP ingest: %v", out)
	})

	It("answers a question about the trace through the copilot", func() {
		var status int
		var out map[string]any
		// The trace is written on ingest; a short poll covers a replica that has not seen it.
		Eventually(func() int {
			status, out = lens("POST", "/traces/"+traceID+"/ask", map[string]any{"question": "In one word, what did the model reply?"})
			return status
		}).WithTimeout(45 * time.Second).WithPolling(5 * time.Second).ShouldNot(Equal(404))
		Expect(status).To(Equal(200), "Ask: %v (503 COPILOT_DISABLED means LOOPTRACE_JUDGE_* is not set)", out)
		answer, _ := out["answer"].(string)
		Expect(strings.TrimSpace(answer)).ToNot(BeEmpty(), "the copilot answered with nothing")
	})

	It("runs an experiment over a dataset of that trace", func() {
		status, out := lens("POST", "/datasets", map[string]any{"name": "validate-lens-judge-" + traceID[:8]})
		Expect(status).To(Equal(200), "create dataset: %v", out)
		dataset, _ = out["id"].(string)
		Expect(dataset).ToNot(BeEmpty())

		status, out = lens("POST", "/datasets/"+dataset+"/items", map[string]any{"traceId": traceID})
		Expect(status).To(BeElementOf(200, 201), "add the trace to the dataset: %v", out)

		status, out = lens("POST", "/experiment-runs", map[string]any{
			"datasetId": dataset, "name": "validate", "variant": map[string]any{"model": "gpt-4o-mini"},
		})
		Expect(status).To(Equal(200), "experiment run: %v (503 RUN_DISABLED means LOOPTRACE_JUDGE_* is not set)", out)
		Expect(out["status"]).To(Equal("completed"), "the run did not complete: %v", out)
		Expect(out["itemCount"]).To(BeNumerically("==", 1))
	})
})
