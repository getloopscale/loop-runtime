// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// S3 edge: the public host the browser reaches the workspace files bucket at. The
// emulator behind it answers every AWS API on one port and serves a presigned request
// without asking any policy, so the edge (infra/staging/edge/Caddyfile) is the only filter.
// This journey sends, anonymously and with no credential, what the filter must refuse,
// and checks that the one request shape it lets through reaches the emulator, whose
// signature check refuses a forged URL.
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=s3-edge
// LIVE pre-conditions: `task staging:edge` serves LOOP_RUNTIME_DOGFOOD_S3_HOST.

package dogfood

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	s3HostEnv       = "LOOP_RUNTIME_DOGFOOD_S3_HOST"
	s3BucketEnv     = "LOOP_RUNTIME_DOGFOOD_S3_BUCKET"
	s3CORSOriginEnv = "LOOP_RUNTIME_DOGFOOD_S3_CORS_ORIGIN"
)

// forgedPresign is the query of a presigned URL whose signature no key made.
func forgedPresign(service string) url.Values {
	q := url.Values{}
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", "AKIAFORGEDFORGEDFORG/20261202/us-east-1/"+service+"/aws4_request")
	q.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
	q.Set("X-Amz-Expires", "300")
	q.Set("X-Amz-SignedHeaders", "host")
	q.Set("X-Amz-Signature", strings.Repeat("0", 64))
	return q
}

var _ = Describe("S3 edge", Label("live", "dogfood", "s3-edge"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		client *http.Client
		base   string
		bucket string
		origin string
	)

	// send makes one request and returns its status and response headers.
	send := func(method, path string, query url.Values, header http.Header, body string) (int, http.Header) {
		target := base + path
		if query != nil {
			target += "?" + query.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
		Expect(err).ToNot(HaveOccurred())
		for k, v := range header {
			req.Header[k] = v
		}
		resp, err := client.Do(req)
		Expect(err).ToNot(HaveOccurred(), "%s %s", method, path)
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return resp.StatusCode, resp.Header
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 2*time.Minute)
		host := os.Getenv(s3HostEnv)
		bucket = os.Getenv(s3BucketEnv)
		origin = os.Getenv(s3CORSOriginEnv)
		Expect(host).ToNot(BeEmpty(), "%s is not set", s3HostEnv)
		Expect(bucket).ToNot(BeEmpty(), "%s is not set", s3BucketEnv)
		Expect(origin).ToNot(BeEmpty(), "%s is not set", s3CORSOriginEnv)
		base = "https://" + host
		client = &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	})

	AfterAll(func() { cancel() })

	It("refuses the other AWS APIs the emulator serves on the same port", func() {
		status, _ := send("GET", "/", nil, nil, "")
		Expect(status).To(Equal(404), "GET / (ListBuckets)")

		status, _ = send("POST", "/", nil, http.Header{
			"X-Amz-Target": {"secretsmanager.ListSecrets"},
			"Content-Type": {"application/x-amz-json-1.1"},
		}, "{}")
		Expect(status).To(Equal(404), "Secrets Manager ListSecrets")

		status, _ = send("POST", "/", nil, http.Header{"Content-Type": {"application/x-www-form-urlencoded"}},
			"Action=GetCallerIdentity&Version=2011-06-15")
		Expect(status).To(Equal(404), "STS GetCallerIdentity")

		status, _ = send("GET", "/"+bucket+"/probe", forgedPresign("secretsmanager"), nil, "")
		Expect(status).To(Equal(404), "a presigned URL scoped to Secrets Manager")
	})

	It("refuses object requests that are not presigned, or not in the workspace files bucket", func() {
		status, _ := send("GET", "/"+bucket+"/probe", nil, nil, "")
		Expect(status).To(Equal(404), "an object request with no signature")

		status, _ = send("GET", "/"+bucket+"/probe", forgedPresign("s3"),
			http.Header{"Authorization": {"AWS4-HMAC-SHA256 Credential=AKIAFORGEDFORGEDFORG/20261202/us-east-1/s3/aws4_request"}}, "")
		Expect(status).To(Equal(404), "a request with an Authorization header")

		status, _ = send("GET", "/another-bucket/probe", forgedPresign("s3"), nil, "")
		Expect(status).To(Equal(404), "a presigned URL of another bucket")

		status, _ = send("DELETE", "/"+bucket+"/probe", forgedPresign("s3"), nil, "")
		Expect(status).To(Equal(404), "DELETE")

		status, _ = send("POST", "/"+bucket+"/probe", forgedPresign("s3"), nil, "")
		Expect(status).To(Equal(404), "POST")
	})

	It("passes a presigned object request to the emulator, which refuses a forged signature", func() {
		status, header := send("GET", "/"+bucket+"/probe", forgedPresign("s3"), nil, "")
		Expect(status).To(Equal(403), "a forged presigned GET in the workspace files bucket")
		Expect(header.Get("Access-Control-Allow-Origin")).To(Equal(origin))
		// What the host serves is a customer's file: sandboxed, and its type not sniffed.
		Expect(header.Get("Content-Security-Policy")).To(Equal("sandbox; default-src 'none'"))
		Expect(header.Get("X-Content-Type-Options")).To(Equal("nosniff"))
	})

	It("answers the console's preflight, and no other origin's", func() {
		status, header := send("OPTIONS", "/"+bucket+"/probe", nil, http.Header{
			"Origin":                        {origin},
			"Access-Control-Request-Method": {"PUT"},
		}, "")
		Expect(status).To(Equal(204), "the console's preflight")
		Expect(header.Get("Access-Control-Allow-Origin")).To(Equal(origin))
		Expect(header.Get("Access-Control-Allow-Methods")).To(ContainSubstring("PUT"))

		status, header = send("OPTIONS", "/"+bucket+"/probe", nil, http.Header{
			"Origin":                        {"https://elsewhere.example"},
			"Access-Control-Request-Method": {"PUT"},
		}, "")
		Expect(status).To(Equal(404), "another origin's preflight")
		Expect(header.Get("Access-Control-Allow-Origin")).To(BeEmpty())
	})
})
