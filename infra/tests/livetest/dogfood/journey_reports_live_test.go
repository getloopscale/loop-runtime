// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Shared reports: an HTML page with its data file, published through the
// engine and opened from the content host the way the console will open it.
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=reports
// LIVE pre-conditions: the API runs with LOOP_RUNTIME_REPORTS_HOST set, and the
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

const reportMarker = "loop-runtime staging report journey"

// reportView is the answer of GET /api/v1/reports/{id}/view and of the public view.
type reportView struct {
	ContentURL string `json:"content_url"`
	ExpiresAt  string `json:"expires_at"`
	Report     struct {
		ID          string `json:"id"`
		Visibility  string `json:"visibility"`
		Version     int    `json:"version"`
		AuthorEmail string `json:"author_email"`
	} `json:"report"`
}

// reportRequest sends one request and returns the status and the body. jwt ""
// sends it anonymously.
func reportRequest(ctx context.Context, env Env, method, target, jwt, contentType string, body io.Reader) (int, http.Header, []byte) {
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

// reportBundle is the multipart body of a publish: an index page and a data file.
func reportBundle(title, version string) (string, *bytes.Buffer) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if title != "" {
		Expect(form.WriteField("title", title)).To(Succeed())
	}
	page := fmt.Sprintf("<!doctype html><title>%s</title><p>%s %s</p><script src=\"app.js\"></script>", reportMarker, reportMarker, version)
	Expect(writePart(form, "file", "index.html", "text/html", []byte(page))).To(Succeed())
	Expect(writePart(form, "file", "data/rows.json", "application/json", []byte(`{"rows":[1,2,3]}`))).To(Succeed())
	Expect(form.Close()).To(Succeed())
	return form.FormDataContentType(), &body
}

var _ = Describe("Shared reports", Label("live", "dogfood", "reports"), Ordered, func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      Env
		jwt      string
		engine   string
		reportID string
		first    reportView
	)

	view := func(target, token string) reportView {
		status, _, raw := reportRequest(ctx, env, http.MethodGet, target, token, "", nil)
		Expect(status).To(Equal(http.StatusOK), "GET %s: %s", target, truncate(string(raw), 400))
		var out reportView
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		Expect(out.ContentURL).To(HavePrefix("https://"))
		Expect(out.ContentURL).To(HaveSuffix("/"))
		return out
	}
	// publicView is the anonymous view, asked of the API on the content host.
	publicView := func() string {
		content, err := url.Parse(first.ContentURL)
		Expect(err).ToNot(HaveOccurred())
		return "https://" + content.Host + "/api/v1/public/reports/" + reportID + "/view"
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
		env = DefaultEnv()
		var err error
		jwt, err = LoadJWT(env)
		Expect(err).ToNot(HaveOccurred(), "JWT seed required")
		Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health prereq")
		engine = strings.TrimRight(env.CloudBaseURL, "/") + "/engine/api/v1/reports"
	})

	AfterAll(func() {
		if reportID != "" {
			cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
			defer stop()
			reportRequest(cleanup, env, http.MethodDelete, engine+"/"+reportID, jwt, "", nil)
		}
		cancel()
	})

	It("publishes a page and its data file", func() {
		contentType, body := reportBundle("Staging report journey", "v1")
		status, _, raw := reportRequest(ctx, env, http.MethodPost, engine, jwt, contentType, body)
		Expect(status).To(Equal(http.StatusCreated), "POST /api/v1/reports: %s", truncate(string(raw), 400))
		var created struct {
			ID         string `json:"id"`
			Visibility string `json:"visibility"`
			Version    int    `json:"version"`
			FileCount  int    `json:"file_count"`
		}
		Expect(json.Unmarshal(raw, &created)).To(Succeed())
		Expect(created.ID).To(HavePrefix("rpt-"))
		Expect(created.Visibility).To(Equal("private"))
		Expect(created.Version).To(Equal(1))
		Expect(created.FileCount).To(Equal(2))
		reportID = created.ID
	})

	It("serves the files to its author from the content host, sandboxed", func() {
		first = view(engine+"/"+reportID+"/view", jwt)
		Expect(first.Report.Version).To(Equal(1))

		status, headers, raw := reportRequest(ctx, env, http.MethodGet, first.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusOK), "GET the content URL: %s", truncate(string(raw), 200))
		Expect(string(raw)).To(ContainSubstring(reportMarker + " v1"))
		Expect(headers.Get("Content-Type")).To(HavePrefix("text/html"))
		csp := headers.Get("Content-Security-Policy")
		Expect(csp).To(ContainSubstring("sandbox allow-scripts"))
		Expect(csp).ToNot(ContainSubstring("allow-same-origin"))
		Expect(csp).To(ContainSubstring("frame-ancestors"))

		status, headers, raw = reportRequest(ctx, env, http.MethodGet, first.ContentURL+"data/rows.json", "", "", nil)
		Expect(status).To(Equal(http.StatusOK))
		Expect(headers.Get("Content-Type")).To(HavePrefix("application/json"))
		Expect(string(raw)).To(ContainSubstring(`"rows"`))
	})

	It("refuses a content URL whose token was changed", func() {
		tampered := strings.Replace(first.ContentURL, "/c/", "/c/x", 1)
		status, _, _ := reportRequest(ctx, env, http.MethodGet, tampered, "", "", nil)
		Expect(status).To(Equal(http.StatusNotFound))
	})

	It("hides a private report from anonymous viewers", func() {
		status, _, _ := reportRequest(ctx, env, http.MethodGet, publicView(), "", "", nil)
		Expect(status).To(Equal(http.StatusNotFound))
	})

	It("opens a public report to anyone, without the author's address", func() {
		patch := strings.NewReader(`{"visibility":"public"}`)
		status, _, raw := reportRequest(ctx, env, http.MethodPatch, engine+"/"+reportID, jwt, "application/json", patch)
		Expect(status).To(Equal(http.StatusOK), "PATCH: %s", truncate(string(raw), 400))

		anonymous := view(publicView(), "")
		Expect(anonymous.Report.Visibility).To(Equal("public"))
		Expect(anonymous.Report.AuthorEmail).To(BeEmpty())
		status, _, raw = reportRequest(ctx, env, http.MethodGet, anonymous.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusOK))
		Expect(string(raw)).To(ContainSubstring(reportMarker))
	})

	It("replaces the files with a new version and stops serving the old one", func() {
		contentType, body := reportBundle("", "v2")
		status, _, raw := reportRequest(ctx, env, http.MethodPost, engine+"/"+reportID+"/versions", jwt, contentType, body)
		Expect(status).To(Equal(http.StatusOK), "POST versions: %s", truncate(string(raw), 400))

		second := view(engine+"/"+reportID+"/view", jwt)
		Expect(second.Report.Version).To(Equal(2))
		status, _, raw = reportRequest(ctx, env, http.MethodGet, second.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusOK))
		Expect(string(raw)).To(ContainSubstring(reportMarker + " v2"))

		status, _, _ = reportRequest(ctx, env, http.MethodGet, first.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusNotFound), "the first version's files are deleted")
	})

	It("deletes the report", func() {
		status, _, _ := reportRequest(ctx, env, http.MethodDelete, engine+"/"+reportID, jwt, "", nil)
		Expect(status).To(Equal(http.StatusNoContent))
		status, _, _ = reportRequest(ctx, env, http.MethodGet, engine+"/"+reportID, jwt, "", nil)
		Expect(status).To(Equal(http.StatusNotFound))
		reportID = ""
	})
})
