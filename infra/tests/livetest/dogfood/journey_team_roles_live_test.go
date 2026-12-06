// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Team roles: a second identity, added to the validation team as a member, switches to
// that team and is refused a route only an admin may call. The member's requests run
// through loop-console's /engine proxy, which names the team in the token it mints, so
// the switch is followed by a new token (getloopscale/loop-console#717, #718).
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=team-roles
// LIVE pre-conditions: infra/staging/validate.sh seeded the member identity and points
// LOOP_RUNTIME_DOGFOOD_MEMBER_SESSION_PATH at its Kratos session.

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	memberSessionPathEnv = "LOOP_RUNTIME_DOGFOOD_MEMBER_SESSION_PATH"
	memberEmailEnv       = "LOOP_RUNTIME_DOGFOOD_MEMBER_EMAIL"
)

// memberToken exchanges the member's Kratos session for a token naming the team the
// member is in at that moment.
func memberToken(ctx context.Context, browser *Browser, env Env) string {
	exchanged, err := browser.Do(ctx, "POST", env.CloudBaseURL+"/v1/auth/session/token", "application/json", map[string]any{}, false)
	Expect(err).ToNot(HaveOccurred())
	Expect(exchanged.Status).To(Equal(200), "the member's session was not exchanged for a token: %s", exchanged.Body)
	token, _ := exchanged.JSON()["access_token"].(string)
	Expect(token).ToNot(BeEmpty(), "the exchange returned no access_token")
	return token
}

// teamOf returns the team a token acts in, as the engine's billing answers it.
func teamOf(ctx context.Context, env Env, token string) string {
	status, billing, err := CurlJSON(ctx, env, "GET", env.CloudBaseURL+"/engine/api/v1/billing", token, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(status).To(Equal(200), "GET /engine/api/v1/billing")
	team, _ := billing["team"].(string)
	Expect(team).To(HavePrefix("tn-"))
	return team
}

// usernameOf finds the username the engine gave an address, in the members of the team
// the token acts in.
func usernameOf(ctx context.Context, env Env, token, email string) string {
	status, body, err := CurlJSON(ctx, env, "GET", env.CloudBaseURL+"/engine/api/v1/teams/members", token, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(status).To(Equal(200), "GET /engine/api/v1/teams/members")
	raw, err := json.Marshal(body["members"])
	Expect(err).ToNot(HaveOccurred())
	var members []struct {
		Username string `json:"username"`
		Email    string `json:"email"`
		Role     string `json:"role"`
	}
	Expect(json.Unmarshal(raw, &members)).To(Succeed())
	for _, m := range members {
		if strings.EqualFold(m.Email, email) {
			return m.Username
		}
	}
	Fail(fmt.Sprintf("%s is not among the members of the token's team: %+v", email, members))
	return ""
}

var _ = Describe("Team roles", Label("live", "dogfood", "team-roles"), Ordered, func() {
	var (
		ctx         context.Context
		cancel      context.CancelFunc
		env         Env
		ownerJWT    string
		team        string
		browser     *Browser
		memberEmail string
		member      string
		added       bool
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())

		var err error
		ownerJWT, err = LoadJWT(env)
		Expect(err).ToNot(HaveOccurred())
		team = teamOf(ctx, env, ownerJWT)

		path := os.Getenv(memberSessionPathEnv)
		Expect(path).ToNot(BeEmpty(), "%s is not set: the journey needs the member identity's Kratos session", memberSessionPathEnv)
		raw, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the operator's environment
		Expect(err).ToNot(HaveOccurred())
		session := strings.TrimSpace(string(raw))
		Expect(session).ToNot(BeEmpty(), "the member's Kratos session file %s is empty", path)
		memberEmail = os.Getenv(memberEmailEnv)
		Expect(memberEmail).ToNot(BeEmpty(), "%s is not set", memberEmailEnv)

		browser, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		// A run that stopped before AfterAll leaves the member in the team, and the next
		// run would start from there: it is removed first. Its username is in whichever
		// team its token acts in.
		member = usernameOf(ctx, env, memberToken(ctx, browser, env), memberEmail)
		_, _, err = CurlJSON(ctx, env, "DELETE",
			env.CloudBaseURL+"/engine/api/v1/teams/members/"+url.PathEscape(member), ownerJWT, nil)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterAll(func() {
		if added {
			status, _, err := CurlJSON(ctx, env, "DELETE",
				env.CloudBaseURL+"/engine/api/v1/teams/members/"+url.PathEscape(member), ownerJWT, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(BeNumerically("<", 300), "the member could not be removed from the validation team")
		}
		cancel()
	})

	// By e-mail address, as the console's Invite dialog sends it (loop-console#724).
	It("the owner adds the member identity to the validation team by its e-mail address", func() {
		own := memberToken(ctx, browser, env)
		Expect(teamOf(ctx, env, own)).ToNot(Equal(team), "the member identity already acts in the validation team before it is added")

		body, err := json.Marshal(map[string]string{"email": memberEmail, "role": "member"})
		Expect(err).ToNot(HaveOccurred())
		status, answer, err := CurlJSON(ctx, env, "POST", env.CloudBaseURL+"/engine/api/v1/teams/members", ownerJWT, body)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(201), "POST /engine/api/v1/teams/members: %v", answer)
		added = true
	})

	It("the member switches to the validation team, and its next token acts there", func() {
		own := memberToken(ctx, browser, env)
		body, err := json.Marshal(map[string]string{"name": team})
		Expect(err).ToNot(HaveOccurred())
		status, answer, err := CurlJSON(ctx, env, "POST", env.CloudBaseURL+"/engine/api/v1/auth/team/switch", own, body)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(200), "POST /engine/api/v1/auth/team/switch: %v", answer)

		Expect(teamOf(ctx, env, memberToken(ctx, browser, env))).To(Equal(team),
			"after the switch the console minted a token for another team")
	})

	It("the member is refused a route only an admin may call", func() {
		token := memberToken(ctx, browser, env)
		body, err := json.Marshal(map[string]string{"username": member, "role": "member"})
		Expect(err).ToNot(HaveOccurred())
		status, answer, err := CurlJSON(ctx, env, "POST", env.CloudBaseURL+"/engine/api/v1/teams/members", token, body)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(403), "a member of the team called POST /engine/api/v1/teams/members: %v", answer)
	})
})
