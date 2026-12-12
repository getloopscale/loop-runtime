// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// The Workspace screen of the console, through the API it calls. The screen is served from
// the app host and talks to it with the Kratos session cookie, on /v1/dashboard/storage
// (loop-console dashboard/src/hooks/workspace/use-storage.ts and
// pages/workspace/workspace-presign.ts). loop-console proxies those calls to loopstore,
// which mints presigned URLs on the public S3 host, so the bytes never pass through the
// console. This journey uploads a file the way the screen does (mint, PUT, commit), finds it
// in the listing, downloads it through a presigned GET and through the preview route and
// compares the bytes, deletes it and checks it is gone. It also checks that an upload URL
// takes only the size and type it was minted for (getloopscale/loop-store#30).
// The s3-edge journeys cover what the S3 host refuses; this one covers the file's life.
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=workspace
// LIVE pre-conditions: loop-console runs with STORAGE_UPSTREAM_URL pointing at loopstore,
// and LOOP_RUNTIME_DOGFOOD_SESSION_PATH holds the validation identity's Kratos session.

package dogfood

import (
	"bytes"
	"context"
	"crypto/rand"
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

// workspaceFile is one entry of the Workspace listing.
type workspaceFile struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	ContentType string `json:"content_type"`
}

var _ = Describe("Workspace files on the console", Label("live", "dogfood", "workspace"), Ordered, func() {
	const contentType = "application/octet-stream"
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      Env
		browser  *Browser
		prefix   string
		path     string
		refused  string
		content  []byte
		uploaded bool
		minted   bool
	)

	storage := func(route string) string { return env.AppBaseURL + "/v1/dashboard/storage/" + route }
	objectRoute := func(p string) string {
		parts := strings.Split(p, "/")
		for i := range parts {
			parts[i] = url.PathEscape(parts[i])
		}
		return "objects/" + strings.Join(parts, "/")
	}

	// mint asks the console for a presigned URL, as the screen does, and returns it.
	mint := func(route string, body map[string]any) string {
		res, err := browser.Do(ctx, "POST", storage(route), "application/json", body, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "%s answered %d: %s", route, res.Status, string(res.Body))
		raw, _ := res.JSON()["url"].(string)
		Expect(raw).ToNot(BeEmpty(), "%s answered no url: %s", route, string(res.Body))
		return raw
	}

	// direct sends one request straight to the S3 host with the headers Chrome adds to the
	// screen's cross-site upload and download (#314), and returns the status and body.
	direct := func(method, target string, body []byte, mime string) (int, []byte) {
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, rdr)
		Expect(err).ToNot(HaveOccurred())
		if mime != "" {
			req.Header.Set("Content-Type", mime)
		}
		req.Header.Set("Origin", env.AppBaseURL)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		resp, err := env.HTTPClient.Do(req)
		Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		Expect(err).ToNot(HaveOccurred())
		return resp.StatusCode, out
	}

	// list returns the files under the journey's prefix, as the screen's listing gives them.
	list := func() []workspaceFile {
		res, err := browser.Do(ctx, "GET", storage("objects?limit=1000&prefix="+url.QueryEscape(prefix)), "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "the listing answered %d: %s", res.Status, string(res.Body))
		var out struct {
			Files []workspaceFile `json:"files"`
		}
		Expect(json.Unmarshal(res.Body, &out)).To(Succeed(), "the listing is not JSON: %s", string(res.Body))
		return out.Files
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		prefix = fmt.Sprintf("workspace-journey/%d/", time.Now().UnixNano())
		path = prefix + "data file.bin"
		refused = prefix + "refused.bin"
		// Random bytes, so a download that returns another object, or text recoded on the
		// way, cannot match by chance.
		content = make([]byte, 4096)
		_, err = rand.Read(content)
		Expect(err).ToNot(HaveOccurred())
	})

	// What the journey wrote goes away even when a step failed halfway. The refused path
	// holds no object, only the reservation its mint made, so 404 is a fine answer there.
	AfterAll(func() {
		defer cancel()
		for _, p := range []struct {
			path string
			used bool
		}{{path, uploaded}, {refused, minted}} {
			if !p.used {
				continue
			}
			res, err := browser.Do(ctx, "DELETE", storage(objectRoute(p.path)), "application/json", nil, false)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.Status).To(BeElementOf(204, 404), "deleting %s answered %d: %s", p.path, res.Status, string(res.Body))
		}
	})

	It("refuses a body of another size or type than the upload URL was minted for (getloopscale/loop-store#30)", func() {
		target := mint("presign-upload", map[string]any{"path": refused, "size": len(content), "content_type": contentType})
		minted = true
		u, err := url.Parse(target)
		Expect(err).ToNot(HaveOccurred())
		signed := strings.Split(u.Query().Get("X-Amz-SignedHeaders"), ";")
		Expect(signed).To(ContainElements("content-length", "content-type"),
			"the upload URL does not sign the declared size and type: %q", u.Query().Get("X-Amz-SignedHeaders"))

		larger := append(append([]byte{}, content...), 0)
		status, body := direct(http.MethodPut, target, larger, contentType)
		Expect(status).To(Equal(403), "a PUT one byte larger than declared answered %d: %s", status, string(body))
		Expect(string(body)).To(ContainSubstring("SignatureDoesNotMatch"))

		status, body = direct(http.MethodPut, target, content[:len(content)-1], contentType)
		Expect(status).To(Equal(403), "a PUT one byte smaller than declared answered %d: %s", status, string(body))
		Expect(string(body)).To(ContainSubstring("SignatureDoesNotMatch"))

		status, body = direct(http.MethodPut, target, content, "text/plain")
		Expect(status).To(Equal(403), "a PUT of another type answered %d: %s", status, string(body))
		Expect(string(body)).To(ContainSubstring("SignatureDoesNotMatch"))

		for _, f := range list() {
			Expect(f.Path).ToNot(Equal(refused), "a file whose upload was refused is in the listing")
		}
	})

	It("uploads a file the way the screen does: mint, PUT to storage, commit", func() {
		target := mint("presign-upload", map[string]any{"path": path, "size": len(content), "content_type": contentType})
		status, body := direct(http.MethodPut, target, content, contentType)
		uploaded = true
		Expect(status).To(Equal(200), "the presigned PUT answered %d: %s", status, string(body))

		res, err := browser.Do(ctx, "POST", storage("presign-commit"), "application/json", map[string]any{"path": path}, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "presign-commit answered %d: %s", res.Status, string(res.Body))
		Expect(res.JSON()["committed"]).To(BeTrue(), "presign-commit did not commit: %s", string(res.Body))
	})

	It("lists the file with its size and type", func() {
		Expect(list()).To(ContainElement(workspaceFile{Path: path, Size: int64(len(content)), ContentType: contentType}))
	})

	It("downloads the same bytes through a presigned GET and through the preview", func() {
		target := mint("presign-download", map[string]any{"path": path})
		status, body := direct(http.MethodGet, target, nil, "")
		Expect(status).To(Equal(200), "the presigned GET answered %d", status)
		Expect(bytes.Equal(body, content)).To(BeTrue(), "the presigned GET returned %d bytes that differ from the %d uploaded", len(body), len(content))

		res, err := browser.Do(ctx, "GET", storage(objectRoute(path)), "*/*", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(200), "the preview answered %d: %s", res.Status, string(res.Body))
		Expect(bytes.Equal(res.Body, content)).To(BeTrue(), "the preview returned %d bytes that differ from the %d uploaded", len(res.Body), len(content))
	})

	It("deletes the file, which then leaves the listing and cannot be read", func() {
		res, err := browser.Do(ctx, "DELETE", storage(objectRoute(path)), "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(204), "deleting %s answered %d: %s", path, res.Status, string(res.Body))
		uploaded = false

		for _, f := range list() {
			Expect(f.Path).ToNot(Equal(path), "the deleted file is still in the listing")
		}
		stat, err := browser.Do(ctx, "GET", storage("stat/"+strings.TrimPrefix(objectRoute(path), "objects/")), "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(stat.Status).To(Equal(404), "stat of the deleted file answered %d: %s", stat.Status, string(stat.Body))
		read, err := browser.Do(ctx, "GET", storage(objectRoute(path)), "*/*", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(read.Status).To(Equal(404), "reading the deleted file answered %d", read.Status)
	})
})
