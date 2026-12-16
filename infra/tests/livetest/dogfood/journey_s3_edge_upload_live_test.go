// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// S3 edge, the path a user takes: the Workspace screen asks loop-console for a presigned
// URL, sends the file straight to the public S3 host, commits it, and reads it back through
// a presigned GET. journey_s3_edge_live_test.go proves what the edge refuses; this proves
// the one shape it lets through works end to end, as the validate identity, with no key of
// its own.
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=s3-upload
// LIVE pre-conditions: loopstore runs with STORAGE_S3_PUBLIC_ENDPOINT set to
// https://$LOOP_RUNTIME_DOGFOOD_S3_HOST, and LOOP_RUNTIME_DOGFOOD_JWT_PATH holds a session.

package dogfood

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("S3 edge upload", Label("live", "dogfood", "s3-upload"), Ordered, func() {
	var (
		ctx     context.Context
		cancel  context.CancelFunc
		env     Env
		jwt     string
		s3Host  string
		path    string
		content string
		putDone bool
	)

	storage := func(route string) string { return env.CloudBaseURL + "/v1/dashboard/storage/" + route }

	// presigned asks the console for a URL and checks it points at the public S3 host.
	presigned := func(route, body string) string {
		status, out, err := CurlJSON(ctx, env, "POST", storage(route), jwt, []byte(body))
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(200), "%s answered %d: %v", route, status, out)
		raw, _ := out["url"].(string)
		u, err := url.Parse(raw)
		Expect(err).ToNot(HaveOccurred(), "%s answered an URL that does not parse", route)
		Expect(u.Host).To(Equal(s3Host), "%s signed the URL for %q, not the public S3 host", route, u.Host)
		return raw
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Minute)
		env = DefaultEnv()
		s3Host = os.Getenv(s3HostEnv)
		Expect(s3Host).ToNot(BeEmpty(), "%s is not set", s3HostEnv)
		var err error
		jwt, err = LoadJWT(env)
		Expect(err).ToNot(HaveOccurred())
		path = fmt.Sprintf("s3-edge-journey/%d.txt", time.Now().UnixNano())
		content = "written by the s3-edge journey at " + time.Now().UTC().Format(time.RFC3339Nano) + "\n"
	})

	// The object goes away even when a step above failed halfway.
	AfterAll(func() {
		defer cancel()
		if !putDone {
			return
		}
		status, out, err := CurlJSON(ctx, env, "DELETE", storage("objects/"+path), jwt, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(BeElementOf(200, 204, 404), "deleting %s answered %d: %v", path, status, out)
	})

	It("uploads a file through a presigned PUT on the public host and commits it", func() {
		target := presigned("presign-upload",
			fmt.Sprintf(`{"path":%q,"size":%d,"content_type":"text/plain"}`, path, len(content)))

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, strings.NewReader(content))
		Expect(err).ToNot(HaveOccurred())
		req.Header.Set("Content-Type", "text/plain")
		// What Chrome adds to the console's upload, which goes to another site. The emulator
		// refuses these headers, so without them this step passed while every browser got a
		// 403 (#314).
		req.Header.Set("Origin", env.AppBaseURL)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		resp, err := env.HTTPClient.Do(req)
		Expect(err).ToNot(HaveOccurred())
		_ = resp.Body.Close()
		putDone = true
		Expect(resp.StatusCode).To(Equal(200), "the presigned PUT answered %d", resp.StatusCode)

		status, out, err := CurlJSON(ctx, env, "POST", storage("presign-commit"), jwt, []byte(fmt.Sprintf(`{"path":%q}`, path)))
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(200), "presign-commit answered %d: %v", status, out)
	})

	// A presigned URL that also names another AWS API in X-Amz-Target still reaches only
	// the S3 object: the edge forwards it, and the emulator must not route it elsewhere.
	It("reads the file back through a presigned GET, even with a Secrets Manager target", func() {
		target := presigned("presign-download", fmt.Sprintf(`{"path":%q}`, path))

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		Expect(err).ToNot(HaveOccurred())
		req.Header.Set("X-Amz-Target", "secretsmanager.ListSecrets")
		// A download opened from the console is a cross-site navigation (#314).
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		resp, err := env.HTTPClient.Do(req)
		Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		got, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		Expect(err).ToNot(HaveOccurred())

		Expect(resp.StatusCode).To(Equal(200), "the presigned GET answered %d", resp.StatusCode)
		Expect(string(got)).To(Equal(content))
	})
})
