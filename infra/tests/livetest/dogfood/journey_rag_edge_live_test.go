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
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The Knowledge Base as a customer's agent uses it: the public /v1/rag routes on the app host,
// where loop-console's forward-auth checks an API key and looprag gets a per-tenant key minted
// with the caller's scopes (/v1/rag/x reaches looprag as /v1/x). The journey mints a key on the
// console with the validation identity's session and walks the loop the Knowledge Base screens
// offer: create a collection, ingest a text document, wait for it to be ready, ask a question
// whose answer cites that document, write and read a wiki page in the collection, and delete
// the collection. Where a screen reads the same data, the journey reads it once through the
// console's /v1/dashboard/rag routes too, so the key and the screens are proven to see the
// same workspace.
//
// Embedding the document and answering both call looprag's model provider (OPENAI_API_KEY from
// the platform secret's data-plane-openai-api-key, the same key loopmem uses). A provider that
// refuses shows as a document that ends `failed` or an ask that is not 200.
//
// The collection and the key are removed at the end, also when a step fails; deleting the
// collection takes its documents and wiki pages with it.
var _ = Describe("Knowledge Base on the app host", Label("live", "dogfood", "rag-edge"), Ordered, func() {
	var (
		ctx          context.Context
		cancel       context.CancelFunc
		env          Env
		browser      *Browser
		keyID        string
		secret       string
		marker       string
		codeName     string
		collectionID string
		documentID   string
		wikiPageID   string
		wikiPageName string
		// An answer is one embedding call and one completion; looprag retries its provider.
		client = &http.Client{Timeout: 120 * time.Second}
	)

	// rag sends a request to the public /v1/rag route, with the key when one is given.
	rag := func(method, path, key string, payload any) (int, map[string]any, string) {
		var body io.Reader
		if payload != nil {
			encoded, err := json.Marshal(payload)
			Expect(err).ToNot(HaveOccurred())
			body = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, env.AppBaseURL+"/v1/rag"+path, body)
		Expect(err).ToNot(HaveOccurred())
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred(), "%s /v1/rag%s", method, path)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out, string(raw)
	}

	// screen reads a /v1/dashboard/rag route with the session, as the Knowledge Base screens do.
	screen := func(path string) (int, map[string]any, string) {
		res, err := browser.Do(ctx, "GET", env.AppBaseURL+"/v1/dashboard/rag"+path, "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		return res.Status, res.JSON(), string(res.Body)
	}

	// ids returns the id of every object in the items list of a response.
	ids := func(out map[string]any) []string {
		var found []string
		list, _ := out["items"].([]any)
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				if id, ok := m["id"].(string); ok {
					found = append(found, id)
				}
			}
		}
		return found
	}

	// waitReady polls a document (or wiki page) until looprag's worker has embedded it. A
	// document that ends `failed` stops the poll at once: waiting longer would not change it.
	waitReady := func(path, what string) {
		var last string
		Eventually(func(g Gomega) {
			status, out, raw := rag("GET", path, secret, nil)
			g.Expect(status).To(Equal(200), "GET /v1/rag%s: %s", path, raw)
			last, _ = out["status"].(string)
			if last == "failed" {
				StopTrying(fmt.Sprintf("the %s ended failed (often a refused OPENAI_API_KEY; read the looprag worker's log): %s", what, raw)).Now()
			}
			g.Expect(last).To(Equal("ready"), "the %s is still %q", what, last)
		}).WithTimeout(3 * time.Minute).WithPolling(3 * time.Second).Should(Succeed())
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Minute)
		env = DefaultEnv()
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		res, err := browser.Do(ctx, "POST", env.AppBaseURL+"/v1/api-keys", "application/json", map[string]any{
			"name":   "validate-rag-edge",
			"scopes": []string{"rag:read", "rag:write", "rag:delete"},
		}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "minting the journey's key: %s", string(res.Body))
		keyID, _ = res.JSON()["id"].(string)
		secret, _ = res.JSON()["secret"].(string)
		Expect(secret).ToNot(BeEmpty(), "the minted key carries no secret")

		raw := make([]byte, 6)
		_, err = rand.Read(raw)
		Expect(err).ToNot(HaveOccurred())
		marker = "kb" + hex.EncodeToString(raw)
		// A made-up code name the model cannot know without reading the document.
		codeName = "Quillfeather" + strings.ToUpper(hex.EncodeToString(raw[:2]))
		wikiPageName = "release-notes-" + marker + ".md"
	})

	AfterAll(func() {
		defer cancel()
		// What a failed step left behind. A collection already deleted answers 404.
		if collectionID != "" {
			status, _, raw := rag("DELETE", "/collections/"+url.PathEscape(collectionID), secret, nil)
			Expect(status).To(BeElementOf(204, 404), "deleting the collection at the end: %s", raw)
		}
		if keyID != "" {
			res, err := browser.Do(ctx, "DELETE", env.AppBaseURL+"/v1/api-keys/"+keyID, "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(BeElementOf(200, 204), "revoking the journey's key")
		}
	})

	It("refuses a call without a key at the console, before looprag", func() {
		status, out, raw := rag("GET", "/collections", "", nil)
		Expect(status).To(Equal(401), "GET /v1/rag/collections without a key: %s (404 means the route is missing)", raw)
		Expect(out["code"]).To(Equal("UNAUTHORIZED"), "the refusal is not the console's: %s", raw)
	})

	It("creates a collection, and the Knowledge Base screen lists it", func() {
		status, out, raw := rag("POST", "/collections", secret, map[string]any{"name": "validate-rag-edge-" + marker})
		Expect(status).To(Equal(201), "POST /v1/rag/collections: %s", raw)
		collectionID, _ = out["id"].(string)
		Expect(collectionID).To(HavePrefix("col_"), "the created collection has no col_ id: %s", raw)

		status, out, raw = screen("/collections")
		Expect(status).To(Equal(200), "GET /v1/dashboard/rag/collections: %s", raw)
		Expect(ids(out)).To(ContainElement(collectionID), "the console's collection list does not show the collection the key created: %s", raw)
	})

	It("ingests a text document and waits until it is ready", func() {
		content := fmt.Sprintf("Release notes for the validation project %s. The project is code-named %s. "+
			"It ships its releases on Tuesdays, and its on-call rotation changes every Monday at 09:00 UTC.",
			marker, codeName)
		status, out, raw := rag("POST", "/documents/raw", secret, map[string]any{
			"collection_id": collectionID,
			"name":          "release-notes-" + marker + ".txt",
			"content":       content,
		})
		Expect(status).To(BeElementOf(200, 201, 202), "POST /v1/rag/documents/raw: %s", raw)
		documentID, _ = out["id"].(string)
		Expect(documentID).To(HavePrefix("doc_"), "the ingested document has no doc_ id: %s", raw)

		waitReady("/documents/"+url.PathEscape(documentID), "document")

		status, out, raw = screen("/documents?collection_id=" + url.QueryEscape(collectionID))
		Expect(status).To(Equal(200), "GET /v1/dashboard/rag/documents: %s", raw)
		Expect(ids(out)).To(ContainElement(documentID), "the console's document list does not show the document: %s", raw)
	})

	It("answers a question about the document and cites it", func() {
		status, out, raw := rag("POST", "/answers", secret, map[string]any{
			"collection_id": collectionID,
			"question":      fmt.Sprintf("What is the code name of the validation project %s?", marker),
		})
		Expect(status).To(Equal(200), "POST /v1/rag/answers: %s (a refused OPENAI_API_KEY shows here; read the looprag log)", raw)
		Expect(out["status"]).To(Equal("completed"), "the answer did not complete: %s", raw)
		answer, _ := out["answer"].(string)
		Expect(strings.ToLower(answer)).To(ContainSubstring(strings.ToLower(codeName)),
			"the answer does not carry the code name that only the document holds: %s", raw)

		var cited []string
		citations, _ := out["citations"].([]any)
		for _, c := range citations {
			if m, ok := c.(map[string]any); ok {
				if id, ok := m["document_id"].(string); ok {
					cited = append(cited, id)
				}
			}
		}
		Expect(cited).To(ContainElement(documentID), "the answer does not cite the document it came from: %s", raw)
	})

	It("writes a wiki page in the collection and reads it back", func() {
		content := fmt.Sprintf("# Release notes %s\n\nThe project %s ships on Tuesdays. The source is %s.\n",
			marker, codeName, documentID)
		status, out, raw := rag("POST", "/wiki/pages", secret, map[string]any{
			"collection_id": collectionID,
			"name":          wikiPageName,
			"content":       content,
		})
		Expect(status).To(BeElementOf(200, 201, 202), "POST /v1/rag/wiki/pages: %s", raw)
		wikiPageID, _ = out["id"].(string)
		Expect(wikiPageID).To(HavePrefix("doc_"), "the wiki page has no doc_ id: %s", raw)

		waitReady("/wiki/pages/"+url.PathEscape(wikiPageID), "wiki page")

		status, out, raw = rag("GET", "/wiki/pages?collection_id="+url.QueryEscape(collectionID), secret, nil)
		Expect(status).To(Equal(200), "GET /v1/rag/wiki/pages: %s", raw)
		Expect(ids(out)).To(ConsistOf(wikiPageID), "the collection's wiki is not exactly the page the journey wrote: %s", raw)

		// The Wiki screen opens a page through the console.
		status, out, raw = screen("/wiki/pages/" + url.PathEscape(wikiPageID))
		Expect(status).To(Equal(200), "GET /v1/dashboard/rag/wiki/pages/{id}: %s", raw)
		Expect(out["name"]).To(Equal(wikiPageName), "the wiki page has another name: %s", raw)
		Expect(out["content"]).To(ContainSubstring(codeName), "the wiki page does not hold what the journey wrote: %s", raw)

		status, out, raw = rag("GET", "/wiki/index?collection_id="+url.QueryEscape(collectionID), secret, nil)
		Expect(status).To(Equal(200), "GET /v1/rag/wiki/index: %s", raw)
		Expect(out["markdown"]).To(ContainSubstring("["+wikiPageName+"]"), "the wiki index does not link the page: %s", raw)
	})

	It("deletes the collection, and neither the key nor the screen finds it again", func() {
		status, _, raw := rag("DELETE", "/collections/"+url.PathEscape(collectionID), secret, nil)
		Expect(status).To(Equal(204), "DELETE /v1/rag/collections/{id}: %s", raw)

		status, _, raw = rag("GET", "/collections/"+url.PathEscape(collectionID), secret, nil)
		Expect(status).To(Equal(404), "the deleted collection still answers: %s", raw)

		status, out, raw := rag("GET", "/collections", secret, nil)
		Expect(status).To(Equal(200), "GET /v1/rag/collections: %s", raw)
		Expect(ids(out)).ToNot(ContainElement(collectionID), "the deleted collection is still listed: %s", raw)

		status, out, raw = screen("/collections")
		Expect(status).To(Equal(200), "GET /v1/dashboard/rag/collections: %s", raw)
		Expect(ids(out)).ToNot(ContainElement(collectionID), "the console still lists the deleted collection: %s", raw)
	})
})
