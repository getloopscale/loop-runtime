// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Argo CD sync: the Argo CD on core answers loop-runtime-api's own credential the way its
// sync client expects. With the token of the Secret loop-runtime-api-tokens it lists the
// Applications, refuses the hard refresh and the sync of an Application that does not exist,
// and refuses a request with no token. These were the live tests of
// api/internal/release/argocd, which no CI job could run (#1368). Argo CD answers 403, not
// 404, for a missing Application (#1502); the journey records what the server does, which
// is what the client has to handle.
//
// The journey leaves with the Argo CD path, when phase 9 removes it.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=argocd-sync
package dogfood

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	argoCDContext   = "core"
	argoCDNamespace = "argocd"
	argoCDService   = "service/argocd-server"
	// The Application no tenant can have: the names are {tenant}-{project}-{env}, and
	// tenants start with tn-.
	argoCDMissingApp = "validate-missing-application"
)

// argoCDAnswer is the status and the start of the body Argo CD answered.
type argoCDAnswer struct {
	status int
	body   string
}

func argoCDCall(ctx context.Context, client *http.Client, method, url, token, body string) (argoCDAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return argoCDAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return argoCDAnswer{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return argoCDAnswer{status: resp.StatusCode, body: string(raw)}, nil
}

var _ = Describe("Argo CD sync", Label("live", "dogfood", "argocd-sync"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		base   string
		token  string
		client = &http.Client{Timeout: 30 * time.Second}
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Minute)
		DeferCleanup(func() { cancel() })

		encoded, err := kubectlStdin(ctx, "", "--context", argoCDContext, "-n", "loop-runtime-system",
			"get", "secret", "loop-runtime-api-tokens", "-o", "jsonpath={.data.argocd-token}")
		Expect(err).ToNot(HaveOccurred(), "read loop-runtime-api's Argo CD token")
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		Expect(err).ToNot(HaveOccurred(), "decode loop-runtime-api's Argo CD token")
		token = strings.TrimSpace(string(raw))
		Expect(token).ToNot(BeEmpty(), "loop-runtime-api-tokens holds no argocd-token")

		address, err := forwardService(ctx, argoCDContext, argoCDNamespace, argoCDService, 80)
		Expect(err).ToNot(HaveOccurred())
		base = "http://" + address
	})

	It("lists the Applications with the API's token", func() {
		answer, err := argoCDCall(ctx, client, http.MethodGet, base+"/api/v1/applications", token, "")
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.status).To(Equal(http.StatusOK), "GET /api/v1/applications: %s", truncate(answer.body, 300))
		var list struct {
			Items []json.RawMessage `json:"items"`
		}
		Expect(json.Unmarshal([]byte(answer.body), &list)).To(Succeed())
	})

	It("refuses the hard refresh and the sync of an Application that does not exist", func() {
		for _, call := range []struct{ method, path, body string }{
			{http.MethodGet, "/api/v1/applications/" + argoCDMissingApp + "?refresh=hard", ""},
			{http.MethodPost, "/api/v1/applications/" + argoCDMissingApp + "/sync", "{}"},
		} {
			answer, err := argoCDCall(ctx, client, call.method, base+call.path, token, call.body)
			Expect(err).ToNot(HaveOccurred())
			Expect(answer.status).To(Equal(http.StatusForbidden),
				fmt.Sprintf("%s %s: %s", call.method, call.path, truncate(answer.body, 300)))
		}
	})

	It("refuses a request with no token", func() {
		answer, err := argoCDCall(ctx, client, http.MethodGet, base+"/api/v1/applications", "", "")
		Expect(err).ToNot(HaveOccurred())
		Expect(answer.status).To(Equal(http.StatusUnauthorized), "GET /api/v1/applications without a token: %s", truncate(answer.body, 300))
	})
})
