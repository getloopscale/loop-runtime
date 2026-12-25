// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Connected apps: a user approves an MCP client on the console's consent screen, finds it
// under Settings, Connected apps (GET /v1/connected-apps), revokes it there
// (DELETE /v1/connected-apps/{client_id}), and the client's tokens stop working
// (loop-console#807).
//
// What a revocation promises, and so what the journey checks: Hydra drops the consent and
// the tokens issued under it, so the refresh token is refused and the authorization server
// answers 401 to the access token. The MCP server checks the access token's signature on its
// own, so it accepts the token until it expires; that is why a registered client's access
// tokens live 15 minutes, which spec 1 checks.
//
// The journey signs in the way the mcp-platform journey does (its helpers live in
// journey_mcp_platform_live_test.go). It needs no project and leaves nothing behind but the
// registered client, which the 06:00 rebuild removes.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=connected-apps
//
// LIVE pre-conditions: infra/validate/validate.sh points LOOP_RUNTIME_DOGFOOD_MCP_URL at the
// MCP server, LOOP_RUNTIME_DOGFOOD_SESSION_PATH at the validation identity's Kratos session,
// LOOP_RUNTIME_DOGFOOD_MEMBER_SESSION_PATH at the member identity's (another team), and
// LOOP_RUNTIME_DOGFOOD_JWT_PATH at the validation identity's engine token.
package dogfood

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// registeredClientTokenLifetime is the most an access token of a dynamically registered
// client may live (loop-console#807); Hydra may count one second more.
const registeredClientTokenLifetime = 15*time.Minute + time.Second

type connectedApp struct {
	ClientID   string   `json:"client_id"`
	ClientName string   `json:"client_name"`
	Scopes     []string `json:"scopes"`
	Resources  []string `json:"resources"`
}

// connectedApps reads Settings, Connected apps as the browser's identity.
func connectedApps(ctx context.Context, env Env, browser *Browser) []connectedApp {
	GinkgoHelper()
	res, err := browser.Do(ctx, http.MethodGet, env.AppBaseURL+"/v1/connected-apps", "application/json", nil, false)
	Expect(err).ToNot(HaveOccurred())
	Expect(res.Status).To(Equal(http.StatusOK), "GET /v1/connected-apps: %s", truncate(string(res.Body), 300))
	var page struct {
		Apps []connectedApp `json:"apps"`
	}
	Expect(json.Unmarshal(res.Body, &page)).To(Succeed(), "GET /v1/connected-apps answered %s", truncate(string(res.Body), 300))
	return page.Apps
}

func findConnectedApp(apps []connectedApp, clientID string) *connectedApp {
	for i := range apps {
		if apps[i].ClientID == clientID {
			return &apps[i]
		}
	}
	return nil
}

// refreshGrant asks the token endpoint for a new access token with a refresh token and
// returns the status and the answer.
func refreshGrant(ctx context.Context, env Env, clientID, refreshToken, resource string) (int, map[string]any) {
	GinkgoHelper()
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
		"resource":      {resource},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.AuthBaseURL+"/oauth2/token", strings.NewReader(form.Encode()))
	Expect(err).ToNot(HaveOccurred())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := env.HTTPClient.Do(req)
	Expect(err).ToNot(HaveOccurred())
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	Expect(err).ToNot(HaveOccurred())
	answer := map[string]any{}
	_ = json.Unmarshal(raw, &answer)
	return resp.StatusCode, answer
}

var _ = Describe("Connected apps", Label("live", "dogfood", "connected-apps"), Ordered, func() {
	var (
		ctx        context.Context
		cancel     context.CancelFunc
		env        Env
		endpoint   string
		team       string
		owner      *Browser
		member     *Browser
		clientID   string
		clientName string
		tokens     mcpTokens
		revoked    bool
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		endpoint = envOr(mcpURLEnv, "")
		Expect(endpoint).ToNot(BeEmpty(), "%s is not set", mcpURLEnv)

		engineJWT, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred())
		team = teamOf(ctx, env, engineJWT)

		session, err := LoadSession()
		Expect(err).ToNot(HaveOccurred())
		owner, err = NewBrowser(env, session)
		Expect(err).ToNot(HaveOccurred())

		memberPath := envOr(memberSessionPathEnv, "")
		Expect(memberPath).ToNot(BeEmpty(), "%s is not set", memberSessionPathEnv)
		memberRaw, err := os.ReadFile(memberPath) //nolint:gosec // G304: the path comes from the operator's environment
		Expect(err).ToNot(HaveOccurred())
		member, err = NewBrowser(env, strings.TrimSpace(string(memberRaw)))
		Expect(err).ToNot(HaveOccurred())

		clientName = "staging-validate connected-apps " + randomToken(6)
	})

	AfterAll(func() {
		// A run that failed before spec 4 still takes the access away.
		if clientID != "" && !revoked {
			cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
			defer stop()
			_, _ = owner.Do(cleanup, http.MethodDelete, env.AppBaseURL+"/v1/connected-apps/"+url.PathEscape(clientID), "application/json", nil, false)
		}
		cancel()
	})

	It("spec 1: an MCP client the user approves gets a working token that lives 15 minutes at most", func() {
		status, answer := registerNamedMCPClient(ctx, env, clientName)
		Expect(status).To(Equal(http.StatusCreated), "POST /oauth2/register: %v", answer)
		clientID, _ = answer["client_id"].(string)
		Expect(clientID).ToNot(BeEmpty())

		tokens = authorizeMCPTokens(ctx, env, owner, clientID, endpoint, team, []string{"openid", "offline_access", "platform.read"})
		Expect(tokens.RefreshToken).ToNot(BeEmpty(), "offline_access was granted and the token endpoint answered no refresh_token")
		claims := tokenClaims(tokens.AccessToken)
		iat, _ := claims["iat"].(float64)
		exp, _ := claims["exp"].(float64)
		Expect(iat).To(BeNumerically(">", 0), "the access token has no iat")
		lifetime := time.Duration(exp-iat) * time.Second
		Expect(lifetime).To(BeNumerically(">", 0))
		Expect(lifetime).To(BeNumerically("<=", registeredClientTokenLifetime),
			"the access token of a registered client lives %s; a revoked client would keep acting that long (loop-console#807)", lifetime)

		who := openMCP(ctx, endpoint, tokens.AccessToken).mustCall(ctx, "whoami", nil)
		Expect(who["client_id"]).To(Equal(clientID))
		status, _, err := CurlJSON(ctx, env, http.MethodGet, env.AuthBaseURL+"/userinfo", tokens.AccessToken, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK), "the authorization server refuses the token it just issued")
	})

	It("spec 2: Settings, Connected apps lists the client with its name, scopes and resource", func() {
		Expect(clientID).ToNot(BeEmpty(), "spec 2 needs the client of spec 1")
		app := findConnectedApp(connectedApps(ctx, env, owner), clientID)
		Expect(app).ToNot(BeNil(), "GET /v1/connected-apps does not list client %s", clientID)
		Expect(app.ClientName).To(Equal(clientName))
		Expect(app.Scopes).To(ContainElement("platform.read"))
		Expect(app.Resources).To(ContainElement(endpoint))
	})

	It("spec 3: another identity neither sees the client nor revokes it", func() {
		Expect(clientID).ToNot(BeEmpty(), "spec 3 needs the client of spec 1")
		Expect(findConnectedApp(connectedApps(ctx, env, member), clientID)).To(BeNil(), "the member identity lists the owner's client")
		res, err := member.Do(ctx, http.MethodDelete, env.AppBaseURL+"/v1/connected-apps/"+url.PathEscape(clientID), "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(http.StatusNotFound), "the member identity's revoke answered %d: %s", res.Status, truncate(string(res.Body), 300))
		Expect(findConnectedApp(connectedApps(ctx, env, owner), clientID)).ToNot(BeNil(), "the member identity's revoke removed the owner's client")
	})

	It("spec 4: revoking the client removes it from the list, and a second revoke answers 404", func() {
		Expect(clientID).ToNot(BeEmpty(), "spec 4 needs the client of spec 1")
		target := env.AppBaseURL + "/v1/connected-apps/" + url.PathEscape(clientID)
		res, err := owner.Do(ctx, http.MethodDelete, target, "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(http.StatusNoContent), "DELETE /v1/connected-apps/%s answered %d: %s", clientID, res.Status, truncate(string(res.Body), 300))
		revoked = true

		Expect(findConnectedApp(connectedApps(ctx, env, owner), clientID)).To(BeNil(), "the revoked client is still listed")
		res, err = owner.Do(ctx, http.MethodDelete, target, "application/json", nil, false)
		Expect(err).ToNot(HaveOccurred())
		Expect(res.Status).To(Equal(http.StatusNotFound), "a second revoke answered %d: %s", res.Status, truncate(string(res.Body), 300))
	})

	It("spec 5: the revoked client's refresh token is refused, and its access token gets 401 from the authorization server", func() {
		Expect(revoked).To(BeTrue(), "spec 5 needs the revocation of spec 4")
		status, answer := refreshGrant(ctx, env, clientID, tokens.RefreshToken, endpoint)
		Expect(status).To(BeNumerically(">=", 400), "the refresh token of a revoked client got a new token (HTTP %d)", status)
		Expect(answer).ToNot(HaveKey("access_token"))
		Expect(answer["error"]).ToNot(BeEmpty(), "the refusal names no OAuth error: %v", answer)

		status, _, err := CurlJSON(ctx, env, http.MethodGet, env.AuthBaseURL+"/userinfo", tokens.AccessToken, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusUnauthorized), "the authorization server still accepts the revoked client's access token")
	})
})
