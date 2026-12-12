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

// Memory as a customer's agent uses it: loop-console's /v1/memory routes, which call loopmem
// with the console's own credential and the caller's identity as the user scope. The journey
// mints an API key on the console with the validation identity's session, writes two facts,
// recalls one, consolidates the scope with one reflect, lists it and forgets it. The key is
// revoked and everything the journey wrote, including what the reflect derived, is forgotten
// at the end.
//
// The facts are stored verbatim: the console asks loopmem for its verbatim path (infer
// false) when the write names who the fact is attributed to, so the stored text holds the
// marker the later steps look for. Embedding the facts and the reflect both call loopmem's
// model provider (OPENAI_API_KEY from the platform secret). A provider that refuses shows as
// 502 MEMORY_UPSTREAM_UNAVAILABLE from the console and fails the step that needed it.
var _ = Describe("Memory on the app host", Label("live", "dogfood", "memory-edge"), Ordered, func() {
	var (
		ctx     context.Context
		cancel  context.CancelFunc
		env     Env
		browser *Browser
		keyID   string
		secret  string
		marker  string
		facts   []string
		written []string
		derived []string
		// A reflect makes a model call that loopmem retries; the client waits longer than
		// loopmem's 60-second attempt.
		client = &http.Client{Timeout: 150 * time.Second}
	)

	// memory sends a request to the console's /v1/memory route, with the key when one is given.
	memory := func(method, path, key string, payload any) (int, map[string]any, string) {
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			Expect(err).ToNot(HaveOccurred())
			body = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, env.AppBaseURL+"/v1/memory"+path, body)
		Expect(err).ToNot(HaveOccurred())
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred(), "%s /v1/memory%s", method, path)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out, string(raw)
	}

	// ids returns the id of every object in a list field of a response.
	ids := func(out map[string]any, field string) []string {
		var found []string
		list, _ := out[field].([]any)
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if id, ok := m["id"].(string); ok {
					found = append(found, id)
				}
			}
		}
		return found
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 6*time.Minute)
		env = DefaultEnv()
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		res, err := browser.Do(ctx, "POST", env.AppBaseURL+"/v1/api-keys", "application/json", map[string]any{
			"name":   "validate-memory-edge",
			"scopes": []string{"memory:read", "memory:write", "memory:delete"},
		}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "minting the journey's key: %s", string(res.Body))
		keyID, _ = res.JSON()["id"].(string)
		secret, _ = res.JSON()["secret"].(string)
		Expect(secret).ToNot(BeEmpty(), "the minted key carries no secret")

		raw := make([]byte, 6)
		_, err = rand.Read(raw)
		Expect(err).ToNot(HaveOccurred())
		marker = "mv" + hex.EncodeToString(raw)
		facts = []string{
			fmt.Sprintf("The validation project %s is code-named Heron.", marker),
			fmt.Sprintf("The validation project %s ships its releases on Fridays.", marker),
		}
	})

	AfterAll(func() {
		defer cancel()
		// What a failed step left behind, and what the reflect derived. A forgotten memory
		// answers 404, which is fine here.
		for _, id := range append(append([]string{}, written...), derived...) {
			status, _, raw := memory("DELETE", "/forget/"+id, secret, nil)
			Expect(status).To(BeElementOf(204, 404), "forgetting %s at the end: %s", id, raw)
		}
		if keyID != "" {
			res, err := browser.Do(ctx, "DELETE", env.AppBaseURL+"/v1/api-keys/"+keyID, "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(BeElementOf(200, 204), "revoking the journey's key")
		}
	})

	It("refuses a call without a key", func() {
		status, _, raw := memory("POST", "/recall", "", map[string]any{"query": "anything"})
		Expect(status).To(Equal(401), "POST /v1/memory/recall without a key: %s (404 means loop-console has no LOOPMEM_BASE_URL)", raw)
	})

	It("remembers two facts with a key minted on the console", func() {
		for _, fact := range facts {
			status, out, raw := memory("POST", "/remember", secret, map[string]any{"text": fact, "attributedTo": "user"})
			Expect(status).To(Equal(201), "remember: %s (502 MEMORY_UPSTREAM_UNAVAILABLE means loopmem failed; read its log)", raw)
			stored := ids(out, "items")
			Expect(stored).To(HaveLen(1), "loopmem stored %d memories for one verbatim fact: %s", len(stored), raw)
			items, _ := out["items"].([]any)
			content, _ := items[0].(map[string]any)["content"].(string)
			Expect(content).To(ContainSubstring(marker), "the stored memory is not the verbatim fact: %s", raw)
			written = append(written, stored[0])
		}
	})

	It("recalls the first fact by its meaning", func() {
		// A replica that has not seen the write yet answers without it; a short poll covers it.
		Eventually(func(g Gomega) {
			status, out, raw := memory("POST", "/recall", secret, map[string]any{
				"query": fmt.Sprintf("What is the code name of validation project %s?", marker),
				"topK":  10,
			})
			g.Expect(status).To(Equal(200), "recall: %s", raw)
			g.Expect(ids(out, "results")).To(ContainElement(written[0]), "recall did not return the fact it was asked about: %s", raw)
		}).WithTimeout(45 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
	})

	It("consolidates the scope with one reflect over both facts", func() {
		status, out, raw := memory("POST", "/reflect", secret, map[string]any{})
		Expect(status).To(Equal(202),
			"reflect: %s (a reflect needs loopmem's model provider: 502 MEMORY_UPSTREAM_UNAVAILABLE means loopmem failed, often a refused OPENAI_API_KEY; read the loopmem pod's log)", raw)

		// loopmem answers ReflectionResult: the memories it read, the memories it derived from
		// them, and a reason when it derived none. sourceIds is set only after the model call,
		// so finding both facts there proves the reflect read them and asked the model.
		sources, _ := out["sourceIds"].([]any)
		var sourceIDs []string
		for _, s := range sources {
			if id, ok := s.(string); ok {
				sourceIDs = append(sourceIDs, id)
			}
		}
		Expect(sourceIDs).To(ContainElements(written[0], written[1]), "the reflect did not read the journey's facts: %s", raw)

		derived = ids(out, "higherOrderMemories")
		count, ok := out["derivedMemoriesCreated"].(float64)
		Expect(ok).To(BeTrue(), "the reflect's answer has no derivedMemoriesCreated: %s", raw)
		Expect(int(count)).To(Equal(len(derived)), "derivedMemoriesCreated disagrees with higherOrderMemories: %s", raw)
		if count == 0 {
			// The model may judge two facts not worth a new one; that is a consolidation that
			// ran. "no-source-memories" would mean the facts were not in the scope.
			Expect(out["reason"]).To(Equal("no-consolidation"), "the reflect derived nothing: %s", raw)
		}
		GinkgoWriter.Printf("reflect derived %d memories from %d sources\n", len(derived), len(sourceIDs))
	})

	It("lists the facts in the caller's memory", func() {
		status, out, raw := memory("GET", "/list?limit=100", secret, nil)
		Expect(status).To(Equal(200), "list: %s", raw)
		Expect(ids(out, "memories")).To(ContainElements(written[0], written[1]), "the list does not hold the journey's facts: %s", raw)
	})

	It("forgets the facts, and the list no longer holds them", func() {
		for _, id := range written {
			status, _, raw := memory("DELETE", "/forget/"+id, secret, nil)
			Expect(status).To(Equal(204), "forget %s: %s", id, raw)
		}
		status, out, raw := memory("GET", "/list?limit=100", secret, nil)
		Expect(status).To(Equal(200), "list: %s", raw)
		listed := strings.Join(ids(out, "memories"), " ")
		for _, id := range written {
			Expect(listed).ToNot(ContainSubstring(id), "a forgotten memory is still listed: %s", raw)
		}
	})
})
