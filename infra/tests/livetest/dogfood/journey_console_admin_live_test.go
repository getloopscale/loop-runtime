// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// The staging console account, admin@getloopscale.com, signs in through the Kratos password
// flow with the password kept on the host, has a verified address and a team. The nightly
// rebuild empties Kratos, and infra/validate/validate.sh seeds the account again on every
// run (#706); this journey proves the seeded account is one a person can use.

package dogfood

import (
	"context"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Console admin account", Label("live", "dogfood", "console-admin"), func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		env    Env
	)

	BeforeEach(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health prereq")
	})

	AfterEach(func() { cancel() })

	It("signs in with its password, has a verified address and gets a token for its team", func() {
		email, password, err := LoadConsoleAdmin()
		Expect(err).ToNot(HaveOccurred())

		browser, answer, err := SignIn(ctx, env, email, password)
		Expect(err).ToNot(HaveOccurred())
		// Only the flow's messages are printed: the answer of a sign-in can carry the session.
		Expect(answer.Status).To(Equal(http.StatusOK), "signing in as %s answered %d: %v", email, answer.Status, answer.JSON()["ui"])

		whoami, err := browser.Do(ctx, http.MethodGet, env.AuthBaseURL+"/sessions/whoami", "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(whoami.Status).To(Equal(http.StatusOK), "the new session is not active")
		identity, _ := whoami.JSON()["identity"].(map[string]any)
		traits, _ := identity["traits"].(map[string]any)
		Expect(traits["email"]).To(Equal(email))
		verified := false
		addresses, _ := identity["verifiable_addresses"].([]any)
		for _, raw := range addresses {
			address, _ := raw.(map[string]any)
			if address["value"] == email && address["verified"] == true {
				verified = true
			}
		}
		Expect(verified).To(BeTrue(), "the address %s is not verified", email)

		exchanged, err := browser.ExchangeSession(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		Expect(exchanged.Status).To(Equal(http.StatusOK), "the session of %s was not exchanged for a token", email)
		token, _ := exchanged.JSON()["access_token"].(string)
		Expect(token).ToNot(BeEmpty())

		status, billing, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/engine/api/v1/billing", token, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK), "the token of %s does not reach the engine", email)
		Expect(billing["team"]).To(HavePrefix("tn-"), "%s has no team", email)

		// The session this journey opened is closed, so the runs do not pile sessions up.
		logout, err := browser.Do(ctx, http.MethodGet, env.AuthBaseURL+"/self-service/logout/browser", "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(logout.Status).To(Equal(http.StatusOK), "no logout URL for the session")
		logoutURL, _ := logout.JSON()["logout_url"].(string)
		Expect(logoutURL).ToNot(BeEmpty())
		closed, err := browser.Do(ctx, http.MethodGet, logoutURL, "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(closed.Status).To(Equal(http.StatusNoContent), "the logout answered %d", closed.Status)
	})
})
