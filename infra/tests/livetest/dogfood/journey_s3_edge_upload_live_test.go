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
// https://$LOOP_RUNTIME_DOGFOOD_S3_HOST, LOOP_RUNTIME_DOGFOOD_S3_ORIGIN says what serves that
// host, and LOOP_RUNTIME_DOGFOOD_JWT_PATH holds a session.

package dogfood

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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

		// A page the console did not serve may not send a file there, even with the URL in hand.
		Expect(PreflightUpload(ctx, env.HTTPClient, target, "https://not-the-console.example")).To(MatchError(ErrPreflightRefused))

		putDone = true
		Expect(BrowserUpload(ctx, env.HTTPClient, target, env.AppBaseURL, "text/plain", content)).To(Succeed())

		status, out, err := CurlJSON(ctx, env, "POST", storage("presign-commit"), jwt, []byte(fmt.Sprintf(`{"path":%q}`, path)))
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(200), "presign-commit answered %d: %v", status, out)
	})

	// get sends a presigned GET as a download the console opens: a cross-site navigation
	// (#314), with header added. It returns the status and the body.
	get := func(target string, header http.Header) (int, string) {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		Expect(err).ToNot(HaveOccurred())
		for k, v := range header {
			req.Header[k] = v
		}
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		resp, err := env.HTTPClient.Do(req)
		Expect(err).ToNot(HaveOccurred())
		defer resp.Body.Close()
		got, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		Expect(err).ToNot(HaveOccurred())
		return resp.StatusCode, string(got)
	}

	It("reads the file back through a presigned GET", func() {
		status, got := get(presigned("presign-download", fmt.Sprintf(`{"path":%q}`, path)), nil)
		Expect(status).To(Equal(200), "the presigned GET answered %d: %s", status, got)
		Expect(got).To(Equal(content))
	})

	// A presigned URL that also names another AWS API in X-Amz-Target reaches no other API.
	// What answers depends on what serves the S3 host (LOOP_RUNTIME_DOGFOOD_S3_ORIGIN): staging's
	// edge passes the request on to the emulator, which must route it by its path and serve
	// the file; Amazon S3 refuses the header, which the URL does not sign (#888).
	It("reaches no other AWS API with a presigned GET that names Secrets Manager", func() {
		want, err := foreignTargetAnswerFor(os.Getenv(S3OriginEnv), content)
		Expect(err).ToNot(HaveOccurred())
		status, got := get(presigned("presign-download", fmt.Sprintf(`{"path":%q}`, path)),
			http.Header{"X-Amz-Target": {"secretsmanager.ListSecrets"}})
		Expect(want.match(status, got)).To(Succeed(), "the presigned GET with a Secrets Manager target")
	})
})
