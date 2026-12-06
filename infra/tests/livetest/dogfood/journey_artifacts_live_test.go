// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Shared artifacts: an HTML page with its data file, published through the
// engine and opened from the content host the way the console will open it.
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=artifacts
// LIVE pre-conditions: the API runs with LOOP_RUNTIME_ARTIFACTS_HOST set, and the
// edge serves that host (EDGE_HOSTS in taskfiles/staging.yml).

package dogfood

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const artifactMarker = "loop-runtime staging artifact journey"

// artifactView is the answer of GET /api/v1/artifacts/{id}/view and of the public view.
type artifactView struct {
	ContentURL string `json:"content_url"`
	ExpiresAt  string `json:"expires_at"`
	Artifact   struct {
		ID          string `json:"id"`
		Visibility  string `json:"visibility"`
		Version     int    `json:"version"`
		AuthorEmail string `json:"author_email"`
	} `json:"artifact"`
}

// artifactRequest sends one request and returns the status and the body. jwt ""
// sends it anonymously.
func artifactRequest(ctx context.Context, env Env, method, target, jwt, contentType string, body io.Reader) (int, http.Header, []byte) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	Expect(err).ToNot(HaveOccurred())
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}
	resp, err := env.HTTPClient.Do(req)
	Expect(err).ToNot(HaveOccurred(), "%s %s", method, target)
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	Expect(err).ToNot(HaveOccurred())
	return resp.StatusCode, resp.Header, raw
}

// artifactBundle is the multipart body of a publish: an index page and a data file.
func artifactBundle(title, version string) (string, *bytes.Buffer) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if title != "" {
		Expect(form.WriteField("title", title)).To(Succeed())
	}
	page := fmt.Sprintf("<!doctype html><title>%s</title><p>%s %s</p><script src=\"app.js\"></script>", artifactMarker, artifactMarker, version)
	Expect(writePart(form, "file", "index.html", "text/html", []byte(page))).To(Succeed())
	Expect(writePart(form, "file", "data/rows.json", "application/json", []byte(`{"rows":[1,2,3]}`))).To(Succeed())
	Expect(form.Close()).To(Succeed())
	return form.FormDataContentType(), &body
}

var _ = Describe("Shared artifacts", Label("live", "dogfood", "artifacts"), Ordered, func() {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		env        Env
		jwt        string
		engine     string
		artifactID string
		first      artifactView
	)

	view := func(target, token string) artifactView {
		status, _, raw := artifactRequest(ctx, env, http.MethodGet, target, token, "", nil)
		Expect(status).To(Equal(http.StatusOK), "GET %s: %s", target, truncate(string(raw), 400))
		var out artifactView
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		Expect(out.ContentURL).To(HavePrefix("https://"))
		Expect(out.ContentURL).To(HaveSuffix("/"))
		return out
	}
	// publicView is the anonymous view, asked of the API on the content host.
	publicView := func() string {
		content, err := url.Parse(first.ContentURL)
		Expect(err).ToNot(HaveOccurred())
		return "https://" + content.Host + "/api/v1/public/artifacts/" + artifactID + "/view"
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
		env = DefaultEnv()
		var err error
		jwt, err = LoadJWT(env)
		Expect(err).ToNot(HaveOccurred(), "JWT seed required")
		Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health prereq")
		engine = strings.TrimRight(env.CloudBaseURL, "/") + "/engine/api/v1/artifacts"
	})

	AfterAll(func() {
		if artifactID != "" {
			cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
			defer stop()
			artifactRequest(cleanup, env, http.MethodDelete, engine+"/"+artifactID, jwt, "", nil)
		}
		cancel()
	})

	It("publishes a page and its data file", func() {
		contentType, body := artifactBundle("Staging artifact journey", "v1")
		status, _, raw := artifactRequest(ctx, env, http.MethodPost, engine, jwt, contentType, body)
		Expect(status).To(Equal(http.StatusCreated), "POST /api/v1/artifacts: %s", truncate(string(raw), 400))
		var created struct {
			ID         string `json:"id"`
			Visibility string `json:"visibility"`
			Version    int    `json:"version"`
			FileCount  int    `json:"file_count"`
		}
		Expect(json.Unmarshal(raw, &created)).To(Succeed())
		Expect(created.ID).To(HavePrefix("art-"))
		Expect(created.Visibility).To(Equal("private"))
		Expect(created.Version).To(Equal(1))
		Expect(created.FileCount).To(Equal(2))
		artifactID = created.ID
	})

	It("serves the files to its author from the content host, sandboxed", func() {
		first = view(engine+"/"+artifactID+"/view", jwt)
		Expect(first.Artifact.Version).To(Equal(1))

		status, headers, raw := artifactRequest(ctx, env, http.MethodGet, first.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusOK), "GET the content URL: %s", truncate(string(raw), 200))
		Expect(string(raw)).To(ContainSubstring(artifactMarker + " v1"))
		Expect(headers.Get("Content-Type")).To(HavePrefix("text/html"))
		csp := headers.Get("Content-Security-Policy")
		Expect(csp).To(ContainSubstring("sandbox allow-scripts"))
		Expect(csp).ToNot(ContainSubstring("allow-same-origin"))
		Expect(csp).To(ContainSubstring("frame-ancestors"))

		status, headers, raw = artifactRequest(ctx, env, http.MethodGet, first.ContentURL+"data/rows.json", "", "", nil)
		Expect(status).To(Equal(http.StatusOK))
		Expect(headers.Get("Content-Type")).To(HavePrefix("application/json"))
		Expect(string(raw)).To(ContainSubstring(`"rows"`))
	})

	It("refuses a content URL whose token was changed", func() {
		tampered := strings.Replace(first.ContentURL, "/c/", "/c/x", 1)
		status, _, _ := artifactRequest(ctx, env, http.MethodGet, tampered, "", "", nil)
		Expect(status).To(Equal(http.StatusNotFound))
	})

	It("hides a private artifact from anonymous viewers", func() {
		status, _, _ := artifactRequest(ctx, env, http.MethodGet, publicView(), "", "", nil)
		Expect(status).To(Equal(http.StatusNotFound))
	})

	It("opens a public artifact to anyone, without the author's address", func() {
		patch := strings.NewReader(`{"visibility":"public"}`)
		status, _, raw := artifactRequest(ctx, env, http.MethodPatch, engine+"/"+artifactID, jwt, "application/json", patch)
		Expect(status).To(Equal(http.StatusOK), "PATCH: %s", truncate(string(raw), 400))

		anonymous := view(publicView(), "")
		Expect(anonymous.Artifact.Visibility).To(Equal("public"))
		Expect(anonymous.Artifact.AuthorEmail).To(BeEmpty())
		status, _, raw = artifactRequest(ctx, env, http.MethodGet, anonymous.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusOK))
		Expect(string(raw)).To(ContainSubstring(artifactMarker))
	})

	It("replaces the files with a new version and stops serving the old one", func() {
		contentType, body := artifactBundle("", "v2")
		status, _, raw := artifactRequest(ctx, env, http.MethodPost, engine+"/"+artifactID+"/versions", jwt, contentType, body)
		Expect(status).To(Equal(http.StatusOK), "POST versions: %s", truncate(string(raw), 400))

		second := view(engine+"/"+artifactID+"/view", jwt)
		Expect(second.Artifact.Version).To(Equal(2))
		status, _, raw = artifactRequest(ctx, env, http.MethodGet, second.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusOK))
		Expect(string(raw)).To(ContainSubstring(artifactMarker + " v2"))

		status, _, _ = artifactRequest(ctx, env, http.MethodGet, first.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusNotFound), "the first version's files are deleted")
	})

	It("deletes the artifact", func() {
		status, _, _ := artifactRequest(ctx, env, http.MethodDelete, engine+"/"+artifactID, jwt, "", nil)
		Expect(status).To(Equal(http.StatusNoContent))
		status, _, _ = artifactRequest(ctx, env, http.MethodGet, engine+"/"+artifactID, jwt, "", nil)
		Expect(status).To(Equal(http.StatusNotFound))
		artifactID = ""
	})
})
