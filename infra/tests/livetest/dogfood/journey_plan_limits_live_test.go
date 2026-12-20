// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Plan limits: the API serves a tenant's plan and limits to the platform services that
// enforce one, authenticated by their workload identity (getloopscale/loop-databases#18).
// The journey asks for short-lived tokens of service accounts in the data plane namespace
// with a TokenRequest, which stores nothing, and calls the API inside the cluster through
// the port-forward validate.sh opens:
//   - loopdatabases, for the audience loop-runtime-api: 200 with the validation team's plan
//     and a finite database_size_mb;
//   - loopdatabases for the cluster's own audience: 401;
//   - the namespace's default account, for loop-runtime-api: 403;
//   - no token: 401.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=plan-limits
package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// APIInternalURLEnv is where validate.sh port-forwards the API's service on the core cluster.
const APIInternalURLEnv = "LOOP_RUNTIME_DOGFOOD_API_INTERNAL_URL"

const planLimitsNamespace = "loop-runtime-data-plane"

var _ = Describe("Plan limits", Label("live", "dogfood", "plan-limits"), Ordered, func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		env    Env
		base   string
		tenant string
	)

	// token asks the core cluster for a ten minute token of a service account.
	token := func(account string, audience ...string) string {
		GinkgoHelper()
		args := []string{"--context", "core", "-n", planLimitsNamespace, "create", "token", account, "--duration", "10m"}
		for _, a := range audience {
			args = append(args, "--audience", a)
		}
		out, err := HostKubectl(ctx, args...)
		Expect(err).ToNot(HaveOccurred(), "a token for %s/%s", planLimitsNamespace, account)
		return strings.TrimSpace(out)
	}

	get := func(bearer string) (int, []byte) {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/internal/v1/tenants/"+tenant+"/plan-limits", nil)
		Expect(err).ToNot(HaveOccurred())
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).ToNot(HaveOccurred(), "GET the plan limits of %s", tenant)
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		Expect(err).ToNot(HaveOccurred())
		return resp.StatusCode, body
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Minute)
		DeferCleanup(func() { cancel() })
		env = DefaultEnv()
		base = strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
		Expect(base).ToNot(BeEmpty(), "set %s: validate.sh port-forwards the API's service", APIInternalURLEnv)
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred())
		tenant = claimTenant(tokenClaims(jwt))
		Expect(tenant).ToNot(BeEmpty(), "the validation identity's token names no team")
	})

	It("answers loopdatabases the team's plan and a finite database size cap", func() {
		status, body := get(token("loopdatabases", "loop-runtime-api"))
		Expect(status).To(Equal(http.StatusOK), "loopdatabases' token for loop-runtime-api: %s", body)
		var answer struct {
			TenantID string `json:"tenant_id"`
			Plan     string `json:"plan"`
			Limits   map[string]struct {
				Hard *int64 `json:"hard_limit"`
			} `json:"limits"`
		}
		Expect(json.Unmarshal(body, &answer)).To(Succeed(), "the answer is not JSON: %s", body)
		Expect(answer.TenantID).To(Equal(tenant))
		Expect(answer.Plan).To(BeElementOf("starter", "pro", "team", "enterprise"))
		size, ok := answer.Limits["database_size_mb"]
		Expect(ok).To(BeTrue(), "the %s plan has no database_size_mb: %s", answer.Plan, body)
		Expect(size.Hard).ToNot(BeNil(), "the %s plan's database size is uncapped", answer.Plan)
		Expect(*size.Hard).To(BeNumerically(">", 0))
		By(fmt.Sprintf("team %s is on %s, with a database size cap of %d MiB and %d limits in all", tenant, answer.Plan, *size.Hard, len(answer.Limits)))
	})

	It("refuses a token for another audience, another account and no token", func() {
		status, body := get(token("loopdatabases"))
		Expect(status).To(Equal(http.StatusUnauthorized), "loopdatabases' token for the cluster's own audience: %s", body)
		status, body = get(token("default", "loop-runtime-api"))
		Expect(status).To(Equal(http.StatusForbidden), "the default account's token: %s", body)
		status, body = get("")
		Expect(status).To(Equal(http.StatusUnauthorized), "no token: %s", body)
	})
})
