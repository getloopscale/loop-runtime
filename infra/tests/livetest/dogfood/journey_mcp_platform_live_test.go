// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// MCP platform: the journey of an agent that operates LoopScale through the platform MCP
// server (#390). It signs in the way an MCP client does (discovery from the 401, dynamic
// client registration, authorization code with PKCE and the resource indicator, the
// console's consent screen with the team choice), then publishes the env-probe app with
// the tools, reads its logs, scales it, sets a secret, finds its own changes in the audit
// trail, and checks the refusals: another team's token, a read-only token and a token
// issued for another resource.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=mcp-platform
//
// LIVE pre-conditions: infra/validate/validate.sh points LOOP_RUNTIME_DOGFOOD_MCP_URL at the
// server, LOOP_RUNTIME_DOGFOOD_SESSION_PATH at the validation identity's Kratos session,
// LOOP_RUNTIME_DOGFOOD_MEMBER_SESSION_PATH at the member identity's (another team), and
// LOOP_RUNTIME_DOGFOOD_JWT_PATH at the validation identity's engine token.
package dogfood

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	mcpURLEnv = "LOOP_RUNTIME_DOGFOOD_MCP_URL"
	// mcpProject is the journey's own project: nothing else uses the name, and the journey
	// deletes it at the end (and at the start, after a run that stopped half way).
	mcpProject = "mcp-validate"
	// mcpRedirectURI is a loopback redirect, as a desktop MCP client registers. Nothing
	// listens there: the journey reads the code from the redirect itself.
	mcpRedirectURI = "http://127.0.0.1:47613/callback"
	// mcpHealthPath is the healthcheck the journey's manifest declares. The probe app
	// answers it, and /health with 404, so the deploy becomes ready only when the
	// platform probes the declared path (#404).
	mcpHealthPath = "/ready"
)

var (
	platformScopes  = []string{"platform.read", "platform.write", "platform.delete"}
	consentOption   = regexp.MustCompile(`<option value="([^"]+)">([^<]*)</option>`)
	consentHidden   = regexp.MustCompile(`<input type="hidden" name="([a-z_]+)" value="([^"]*)">`)
	consentSelector = `name="consent_challenge"`
)

func randomToken(n int) string {
	b := make([]byte, n)
	_, err := rand.Read(b)
	Expect(err).ToNot(HaveOccurred())
	return base64.RawURLEncoding.EncodeToString(b)
}

// tokenClaims reads the claims of a JWT without verifying it: the server verifies, the
// journey only checks what the token says.
func tokenClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	Expect(parts).To(HaveLen(3), "the access token is not a JWT")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	Expect(err).ToNot(HaveOccurred())
	claims := map[string]any{}
	Expect(json.Unmarshal(raw, &claims)).To(Succeed())
	return claims
}

func claimTenant(claims map[string]any) string {
	if t, _ := claims["tenant_id"].(string); t != "" {
		return t
	}
	ext, _ := claims["ext"].(map[string]any)
	t, _ := ext["tenant_id"].(string)
	return t
}

func stringsOf(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// registerMCPClient registers a public client the way an MCP client does (RFC 7591) and
// returns the answer.
func registerMCPClient(ctx context.Context, env Env) (int, map[string]any) {
	return registerNamedMCPClient(ctx, env, "staging-validate mcp-platform")
}

// registrationRateLimitWait bounds how long a call to /oauth2/register or /oauth2/register/<id>
// waits out the console's limit of 10 calls a minute per client address. The journeys that
// register clients share the validate host's address, so a run can meet the limit (#483).
const registrationRateLimitWait = 70 * time.Second

// registerNamedMCPClient is registerMCPClient with the client name the consent screen and
// the connected apps show.
func registerNamedMCPClient(ctx context.Context, env Env, name string) (int, map[string]any) {
	body, err := json.Marshal(map[string]any{
		"client_name":                name,
		"redirect_uris":              []string{mcpRedirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	Expect(err).ToNot(HaveOccurred())
	status, answer, err := CurlJSONHonoringRateLimit(ctx, env, http.MethodPost, env.AuthBaseURL+"/oauth2/register", "", body, registrationRateLimitWait)
	Expect(err).ToNot(HaveOccurred())
	return status, answer
}

// authorizeMCP runs the authorization code flow with PKCE for clientID as the identity
// whose Kratos session the browser carries, approves the consent screen for team, and
// returns the access token.
func authorizeMCP(ctx context.Context, env Env, browser *Browser, clientID, resource, team string, scopes []string) string {
	GinkgoHelper()
	return authorizeMCPTokens(ctx, env, browser, clientID, resource, team, scopes).AccessToken
}

// mcpTokens is what the token endpoint answers for an authorization code. RefreshToken is
// empty unless the scopes asked for offline_access.
type mcpTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// authorizeMCPTokens is authorizeMCP returning the refresh token as well.
func authorizeMCPTokens(ctx context.Context, env Env, browser *Browser, clientID, resource, team string, scopes []string) mcpTokens {
	GinkgoHelper()
	verifier := randomToken(32)
	challenge := sha256.Sum256([]byte(verifier))
	state := randomToken(16)
	query := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {mcpRedirectURI},
		"scope":                 {strings.Join(scopes, " ")},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
		"resource":              {resource},
	}
	next := env.AuthBaseURL + "/oauth2/auth?" + query.Encode()
	consented := false
	for step := 0; step < 20; step++ {
		Expect(ctx.Err()).ToNot(HaveOccurred())
		if strings.HasPrefix(next, mcpRedirectURI) {
			back, err := url.Parse(next)
			Expect(err).ToNot(HaveOccurred())
			Expect(back.Query().Get("error")).To(BeEmpty(), "the authorization ended in an error: %s", back.Query().Get("error_description"))
			Expect(back.Query().Get("state")).To(Equal(state), "the redirect carries another state")
			Expect(consented).To(BeTrue(), "the code came back without the consent screen")
			return exchangeCode(ctx, env, clientID, back.Query().Get("code"), verifier, resource)
		}
		page, err := browser.Do(ctx, http.MethodGet, next, "text/html", nil, false)
		Expect(err).ToNot(HaveOccurred())
		if page.Location != "" {
			next = page.Location
			continue
		}
		body := string(page.Body)
		Expect(page.Status).To(Equal(http.StatusOK), "GET %s answered %d: %.300s", next, page.Status, body)
		Expect(body).To(ContainSubstring(consentSelector),
			"the authorization stopped on a page that is not the consent screen (is the identity's session valid?): %.300s", body)

		form := url.Values{"action": {"approve"}}
		for _, hidden := range consentHidden.FindAllStringSubmatch(body, -1) {
			form.Set(hidden[1], html.UnescapeString(hidden[2]))
		}
		Expect(form.Get("consent_challenge")).ToNot(BeEmpty())
		Expect(form.Get("csrf_token")).ToNot(BeEmpty())
		var offered []string
		for _, option := range consentOption.FindAllStringSubmatch(body, -1) {
			offered = append(offered, html.UnescapeString(option[1]))
		}
		Expect(offered).To(ContainElement(team), "the consent screen does not offer team %s", team)
		form.Set("team", team)

		consentURL, err := url.Parse(next)
		Expect(err).ToNot(HaveOccurred())
		decided, err := browser.Do(ctx, http.MethodPost, consentURL.Scheme+"://"+consentURL.Host+"/auth/consent", "text/html", form, true)
		Expect(err).ToNot(HaveOccurred())
		Expect(decided.Location).ToNot(BeEmpty(), "the consent decision answered %d without a redirect: %.300s", decided.Status, decided.Body)
		consented = true
		next = decided.Location
	}
	Fail("the authorization did not come back to the client within 20 redirects")
	return mcpTokens{}
}

func exchangeCode(ctx context.Context, env Env, clientID, code, verifier, resource string) mcpTokens {
	GinkgoHelper()
	Expect(code).ToNot(BeEmpty(), "the redirect carries no code")
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {mcpRedirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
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
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "the token endpoint refused the code: %s", raw)
	var tokens mcpTokens
	Expect(json.Unmarshal(raw, &tokens)).To(Succeed())
	Expect(tokens.AccessToken).ToNot(BeEmpty(), "the token endpoint answered no access_token")
	return tokens
}

// mcpSession is a minimal MCP client over Streamable HTTP: JSON-RPC posts with the bearer
// token and the session id the gateway assigns on initialize.
type mcpSession struct {
	endpoint string
	token    string
	session  string
	client   *http.Client
	nextID   int
}

func (s *mcpSession) post(ctx context.Context, method string, params any, notify bool) (int, map[string]any) {
	GinkgoHelper()
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if !notify {
		s.nextID++
		message["id"] = s.nextID
	}
	body, err := json.Marshal(message)
	Expect(err).ToNot(HaveOccurred())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	Expect(err).ToNot(HaveOccurred())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	if s.session != "" {
		req.Header.Set("Mcp-Session-Id", s.session)
	}
	resp, err := s.client.Do(req)
	Expect(err).ToNot(HaveOccurred())
	defer resp.Body.Close()
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
		s.session = id
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	Expect(err).ToNot(HaveOccurred())
	if notify || resp.StatusCode != http.StatusOK {
		return resp.StatusCode, map[string]any{"body": string(raw), "www-authenticate": resp.Header.Get("WWW-Authenticate")}
	}
	payload := raw
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		payload = nil
		scanner := bufio.NewScanner(bytes.NewReader(raw))
		scanner.Buffer(make([]byte, 64<<10), 8<<20)
		for scanner.Scan() {
			if data, ok := strings.CutPrefix(scanner.Text(), "data:"); ok {
				payload = []byte(strings.TrimSpace(data))
			}
		}
	}
	out := map[string]any{}
	Expect(json.Unmarshal(payload, &out)).To(Succeed(), "%s answered something that is not JSON-RPC: %.300s", method, raw)
	Expect(out["error"]).To(BeNil(), "%s answered a protocol error: %v", method, out["error"])
	return resp.StatusCode, out
}

func openMCP(ctx context.Context, endpoint, token string) *mcpSession {
	GinkgoHelper()
	s := &mcpSession{endpoint: endpoint, token: token, client: &http.Client{Timeout: 90 * time.Second}}
	status, _ := s.post(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "staging-validate", "version": "1"},
	}, false)
	Expect(status).To(Equal(http.StatusOK), "initialize")
	s.post(ctx, "notifications/initialized", map[string]any{}, true)
	return s
}

// call runs one tool and returns its text and whether it is an error result.
// cleanupCall calls a tool from a DeferCleanup with a context of its own. For the last spec of
// the ordered container, Ginkgo runs AfterAll, which cancels the journey's context, before the
// spec's DeferCleanup; a cleanup on that context failed a spec whose body had passed.
func cleanupCall(s *mcpSession, tool string, args map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, _ = s.call(ctx, tool, args)
}

func (s *mcpSession) call(ctx context.Context, tool string, args map[string]any) (string, bool) {
	GinkgoHelper()
	status, out := s.post(ctx, "tools/call", map[string]any{"name": tool, "arguments": args}, false)
	Expect(status).To(Equal(http.StatusOK), "tools/call %s: %v", tool, out)
	result, _ := out["result"].(map[string]any)
	isError, _ := result["isError"].(bool)
	var text strings.Builder
	content, _ := result["content"].([]any)
	for _, c := range content {
		if item, ok := c.(map[string]any); ok {
			if t, ok := item["text"].(string); ok {
				text.WriteString(t)
			}
		}
	}
	return text.String(), isError
}

// mustCall runs a tool that has to succeed and decodes its JSON answer.
func (s *mcpSession) mustCall(ctx context.Context, tool string, args map[string]any) map[string]any {
	GinkgoHelper()
	text, isError := s.call(ctx, tool, args)
	Expect(isError).To(BeFalse(), "%s failed: %s", tool, text)
	out := map[string]any{}
	Expect(json.Unmarshal([]byte(text), &out)).To(Succeed(), "%s answered something that is not a JSON object: %.300s", tool, text)
	return out
}

// probeFiles are the env-probe fixture's files without its manifest, which the tool takes
// separately.
func probeFiles() []map[string]any {
	GinkgoHelper()
	var files []map[string]any
	Expect(fs.WalkDir(probeFixture, probeFixtureRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || strings.HasSuffix(path, "/"+probeManifestPath) {
			return err
		}
		data, err := probeFixture.ReadFile(path)
		if err != nil {
			return err
		}
		files = append(files, map[string]any{"path": strings.TrimPrefix(path, probeFixtureRoot+"/"), "content": string(data)})
		return nil
	})).To(Succeed())
	Expect(files).ToNot(BeEmpty())
	return files
}

var _ = Describe("MCP platform", Label("live", "dogfood", "mcp-platform"), Ordered, func() {
	var (
		ctx         context.Context
		cancel      context.CancelFunc
		env         Env
		endpoint    string
		metadataURL string
		team        string
		engineJWT   string
		owner       *Browser
		member      *Browser
		clientID    string
		token       string
		mcp         *mcpSession
		appURL      string
		marker      string
		secretName  string
		secretValue string
		created     bool
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		endpoint = envOr(mcpURLEnv, "")
		Expect(endpoint).ToNot(BeEmpty(), "%s is not set", mcpURLEnv)
		parsed, err := url.Parse(endpoint)
		Expect(err).ToNot(HaveOccurred())
		metadataURL = parsed.Scheme + "://" + parsed.Host + "/.well-known/oauth-protected-resource" + parsed.Path

		engineJWT, err = LoadJWT(env)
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
		memberSession := strings.TrimSpace(string(memberRaw))
		Expect(memberSession).ToNot(BeEmpty(), "the member's Kratos session file %s is empty", memberPath)
		member, err = NewBrowser(env, memberSession)
		Expect(err).ToNot(HaveOccurred())

		marker = "mcp-" + randomToken(8)
		secretName = "PROBE_MCP_SECRET"
		secretValue, err = NewSecretValue()
		Expect(err).ToNot(HaveOccurred())
	})

	AfterAll(func() {
		// A run that failed half way still removes the project it created.
		if created && mcp != nil {
			_, _ = mcp.call(ctx, "delete_project", map[string]any{"project": mcpProject})
		}
		cancel()
	})

	It("spec 1: without a token the server answers 401 and points at its resource metadata", func() {
		status, out := (&mcpSession{endpoint: endpoint, client: env.HTTPClient}).post(ctx, "initialize", map[string]any{}, false)
		Expect(status).To(Equal(http.StatusUnauthorized))
		Expect(out["www-authenticate"]).To(ContainSubstring(`resource_metadata="` + metadataURL + `"`))
	})

	It("spec 2: the resource metadata names the authorization server and its scopes, which advertises registration", func() {
		status, prm, err := CurlJSON(ctx, env, http.MethodGet, metadataURL, "", nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK), "GET %s", metadataURL)
		Expect(prm["resource"]).To(Equal(endpoint))
		Expect(stringsOf(prm["authorization_servers"])).To(ContainElement(env.AuthBaseURL + "/"))
		Expect(stringsOf(prm["scopes_supported"])).To(ContainElements(platformScopes))

		status, as, err := CurlJSON(ctx, env, http.MethodGet, env.AuthBaseURL+"/.well-known/oauth-authorization-server", "", nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK))
		Expect(as["registration_endpoint"]).To(Equal(env.AuthBaseURL + "/oauth2/register"))
		Expect(stringsOf(as["code_challenge_methods_supported"])).To(ContainElement("S256"))
	})

	It("spec 3: a public client registers itself, and the answer carries no empty member", func() {
		status, answer := registerMCPClient(ctx, env)
		Expect(status).To(Equal(http.StatusCreated), "POST /oauth2/register: %v", answer)
		clientID, _ = answer["client_id"].(string)
		Expect(clientID).ToNot(BeEmpty())
		for key, value := range answer {
			Expect(value).ToNot(Or(BeNil(), Equal("")), "the registration answers %s empty; MCP clients refuse it (loop-console#804)", key)
		}
	})

	It("spec 4: the user signs in, picks the team and approves; the token is for the MCP server and that team", func() {
		Expect(clientID).ToNot(BeEmpty(), "spec 4 needs the client of spec 3")
		token = authorizeMCP(ctx, env, owner, clientID, endpoint, team, append([]string{"openid", "offline_access"}, platformScopes...))
		claims := tokenClaims(token)
		Expect(stringsOf(claims["aud"])).To(Equal([]string{endpoint}))
		Expect(claimTenant(claims)).To(Equal(team))
		Expect(stringsOf(claims["scp"])).To(ContainElements(platformScopes))
	})

	It("spec 5: initialize and tools/list show the catalog, with the destructive tools marked", func() {
		Expect(token).ToNot(BeEmpty(), "spec 5 needs the token of spec 4")
		mcp = openMCP(ctx, endpoint, token)
		_, out := mcp.post(ctx, "tools/list", map[string]any{}, false)
		result, _ := out["result"].(map[string]any)
		tools, _ := result["tools"].([]any)
		annotations := map[string]map[string]any{}
		for _, raw := range tools {
			tool, _ := raw.(map[string]any)
			name, _ := tool["name"].(string)
			a, _ := tool["annotations"].(map[string]any)
			annotations[name] = a
		}
		for _, name := range []string{"whoami", "create_project", "deploy_from_source", "get_build", "get_runtime_logs", "scale", "set_secret", "list_audit_events", "delete_project"} {
			Expect(annotations).To(HaveKey(name), "tools/list has no %s", name)
		}
		Expect(annotations["delete_project"]["destructiveHint"]).To(BeTrue())
		Expect(annotations["get_runtime_logs"]["readOnlyHint"]).To(BeTrue())

		who := mcp.mustCall(ctx, "whoami", nil)
		Expect(who["active_team"]).To(Equal(team))
		Expect(who["client_id"]).To(Equal(clientID))
	})

	It("spec 6: the agent creates a project, deploys the app from source with a healthcheck other than /health, and the app answers on its URL", func() {
		Expect(mcp).ToNot(BeNil(), "spec 6 needs the session of spec 5")
		// A run that stopped before AfterAll leaves the project behind.
		_, _ = mcp.call(ctx, "delete_project", map[string]any{"project": mcpProject})
		mcp.mustCall(ctx, "create_project", map[string]any{"name": mcpProject})
		created = true

		manifestRaw, err := ProbeAppManifest(mcpProject)
		Expect(err).ToNot(HaveOccurred())
		manifest := map[string]any{}
		Expect(json.Unmarshal(manifestRaw, &manifest)).To(Succeed())
		services, _ := manifest["services"].([]any)
		Expect(services).To(HaveLen(1), "the probe app manifest declares one service")
		service, _ := services[0].(map[string]any)
		Expect(service).ToNot(BeNil())
		service["healthcheck"] = mcpHealthPath
		service["start"] = "node server.js --health-path=" + mcpHealthPath
		deployed := mcp.mustCall(ctx, "deploy_from_source", map[string]any{
			"project": mcpProject, "environment": ProbeEnvironment, "manifest": manifest, "files": probeFiles(),
		})
		buildID, _ := deployed["build_id"].(string)
		Expect(buildID).ToNot(BeEmpty(), "deploy_from_source answered no build_id: %v", deployed)

		Expect(WaitFor(ctx, "spec 6: build "+buildID+" succeeds", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			text, isError := mcp.call(ctx, "get_build", map[string]any{"build_id": buildID})
			if isError {
				return false, text
			}
			var build struct {
				Status string `json:"status"`
				Error  string `json:"error"`
			}
			if err := json.Unmarshal([]byte(text), &build); err != nil {
				return false, err.Error()
			}
			if BuildOutcome(build.Status) == "failed" {
				Fail(fmt.Sprintf("build %s ended %s: %s", buildID, build.Status, build.Error))
			}
			return BuildOutcome(build.Status) == "succeeded", "build status " + build.Status
		})).To(Succeed())

		Expect(WaitFor(ctx, "spec 6: the release of build "+buildID+" is active with a URL", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			text, isError := mcp.call(ctx, "get_project_status", map[string]any{"project": mcpProject, "environment": ProbeEnvironment})
			if isError {
				return false, text
			}
			var status ProjectStatus
			if err := json.Unmarshal([]byte(text), &status); err != nil {
				return false, err.Error()
			}
			if status.ActiveRelease == nil || status.ActiveRelease.BuildID != buildID {
				return false, "the active release is not of build " + buildID + ", sync " + status.SyncStatus
			}
			appURL = status.URL
			return appURL != "", "the active release has no URL"
		})).To(Succeed())

		Expect(WaitFor(ctx, "spec 6: GET "+appURL+mcpHealthPath+" answers 200", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := CallApp(ctx, env.HTTPClient, appURL, mcpHealthPath)
			if err != nil {
				return false, err.Error()
			}
			return status == http.StatusOK, fmt.Sprintf("HTTP %d", status)
		})).To(Succeed())
		// The release went active, so the probes passed; with /health answering 404 they
		// can only have requested the declared path (#404). The answer must be the app's own:
		// on 1f9665974 the edge answered 503 "no available server" 57 ms after the app served
		// /ready, and that says nothing about the probes.
		var health AppReply
		Expect(WaitFor(ctx, "spec 6: the app itself answers GET "+appURL+"/health", 2*time.Minute, pollInterval, func(ctx context.Context) (bool, string) {
			answer, err := AppAnswer(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return false, err.Error()
			}
			health = answer
			if !answer.FromApp {
				// Waited through, never hidden: the rate of these is #2022's measure.
				GinkgoWriter.Println(EdgeAnswerLine(time.Now(), "/health", answer))
			}
			return answer.FromApp, answer.String()
		})).To(Succeed())
		Expect(health.Status).To(Equal(http.StatusNotFound), "the app answers /health with %s, so the deploy does not prove the probes use %s", health, mcpHealthPath)
	})

	It("spec 7: get_runtime_logs brings back a request the app just served", func() {
		Expect(appURL).ToNot(BeEmpty(), "spec 7 needs the app of spec 6")
		Expect(WaitFor(ctx, "spec 7: the log line of marker "+marker+" is read through the tool", 3*time.Minute, pollInterval, func(ctx context.Context) (bool, string) {
			if _, err := CallApp(ctx, env.HTTPClient, appURL, mcpHealthPath+"?marker="+marker); err != nil {
				return false, err.Error()
			}
			text, isError := mcp.call(ctx, "get_runtime_logs", map[string]any{
				"project": mcpProject, "environment": ProbeEnvironment, "since": "10m", "contains": marker, "wait_seconds": 10,
			})
			if isError {
				return false, text
			}
			return strings.Contains(text, marker), "no line with the marker yet"
		})).To(Succeed())
	})

	It("spec 8: scale sets two replicas, then one", func() {
		Expect(appURL).ToNot(BeEmpty(), "spec 8 needs the app of spec 6")
		for _, replicas := range []int{2, 1} {
			text, isError := mcp.call(ctx, "scale", map[string]any{
				"project": mcpProject, "environment": ProbeEnvironment, "app": ProbeApp, "replicas": replicas,
			})
			Expect(isError).To(BeFalse(), "scale to %d: %s", replicas, text)
		}
	})

	It("spec 9: set_secret stores a secret, and list_secrets shows its name without its value", func() {
		Expect(appURL).ToNot(BeEmpty(), "spec 9 needs the app of spec 6")
		text, isError := mcp.call(ctx, "set_secret", map[string]any{
			"project": mcpProject, "environment": ProbeEnvironment, "app": ProbeApp, "name": secretName, "value": secretValue,
		})
		Expect(isError).To(BeFalse(), "set_secret: %s", text)
		Expect(text).ToNot(ContainSubstring(secretValue), "set_secret echoed the value")

		listed, isError := mcp.call(ctx, "list_secrets", map[string]any{"project": mcpProject, "environment": ProbeEnvironment})
		Expect(isError).To(BeFalse(), "list_secrets: %s", listed)
		Expect(listed).To(ContainSubstring(secretName))
		Expect(listed).ToNot(ContainSubstring(secretValue), "list_secrets shows the value")
	})

	It("spec 10: the audit trail records the changes with the MCP client they came through", func() {
		Expect(created).To(BeTrue(), "spec 10 needs the project of spec 6")
		text, isError := mcp.call(ctx, "list_audit_events", map[string]any{"limit": 100})
		Expect(isError).To(BeFalse(), "list_audit_events: %s", text)
		var page struct {
			Entries []struct {
				Action   string         `json:"action"`
				Metadata map[string]any `json:"metadata"`
			} `json:"entries"`
		}
		Expect(json.Unmarshal([]byte(text), &page)).To(Succeed(), "list_audit_events answered %.300s", text)
		var through []string
		for _, entry := range page.Entries {
			if entry.Metadata["client"] == "mcp/"+clientID {
				through = append(through, entry.Action)
			}
		}
		Expect(through).ToNot(BeEmpty(), "no audit entry names mcp/%s", clientID)
		Expect(through).To(ContainElement("project.created"), "the actions recorded through the client: %v", through)
	})

	It("spec 11: a token of another team neither sees nor changes the project", func() {
		Expect(created).To(BeTrue(), "spec 11 needs the project of spec 6")
		status, answer := registerMCPClient(ctx, env)
		Expect(status).To(Equal(http.StatusCreated), "%v", answer)
		otherClient, _ := answer["client_id"].(string)

		// The member identity's own team: the first one the consent screen offers that is
		// not the validation team.
		memberEngine := memberToken(ctx, member, env)
		memberTeam := teamOf(ctx, env, memberEngine)
		Expect(memberTeam).ToNot(Equal(team), "the member identity acts in the validation team; team-roles did not clean up")
		other := openMCP(ctx, endpoint, authorizeMCP(ctx, env, member, otherClient, endpoint, memberTeam, append([]string{"openid"}, platformScopes...)))

		listed := other.mustCall(ctx, "list_projects", nil)
		raw, err := json.Marshal(listed)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(raw)).ToNot(ContainSubstring(`"`+mcpProject+`"`), "another team lists the project")
		_, isError := other.call(ctx, "get_project", map[string]any{"project": mcpProject})
		Expect(isError).To(BeTrue(), "another team reads the project")
		_, isError = other.call(ctx, "scale", map[string]any{"project": mcpProject, "environment": ProbeEnvironment, "app": ProbeApp, "replicas": 3})
		Expect(isError).To(BeTrue(), "another team scales the project")
	})

	It("spec 12: a token with platform.read alone is refused a change", func() {
		Expect(created).To(BeTrue(), "spec 12 needs the project of spec 6")
		status, answer := registerMCPClient(ctx, env)
		Expect(status).To(Equal(http.StatusCreated), "%v", answer)
		readClient, _ := answer["client_id"].(string)
		readOnly := authorizeMCP(ctx, env, owner, readClient, endpoint, team, []string{"openid", "platform.read"})
		Expect(stringsOf(tokenClaims(readOnly)["scp"])).ToNot(ContainElement("platform.write"))

		session := openMCP(ctx, endpoint, readOnly)
		session.mustCall(ctx, "get_project", map[string]any{"project": mcpProject})
		text, isError := session.call(ctx, "scale", map[string]any{"project": mcpProject, "environment": ProbeEnvironment, "app": ProbeApp, "replicas": 2})
		Expect(isError).To(BeTrue(), "a read-only token scaled the project: %s", text)
		Expect(text).To(ContainSubstring("platform.write"))
	})

	It("spec 13: a token issued for another resource gets 401", func() {
		Expect(slices.Contains(stringsOf(tokenClaims(engineJWT)["aud"]), endpoint)).To(BeFalse(),
			"the engine token is issued for the MCP server; the spec needs a token of another resource")
		status, out := (&mcpSession{endpoint: endpoint, token: engineJWT, client: env.HTTPClient}).post(ctx, "initialize", map[string]any{}, false)
		Expect(status).To(Equal(http.StatusUnauthorized), "the MCP server accepted a token of another resource: %v", out)
	})

	It("spec 14: delete_project removes the project", func() {
		Expect(created).To(BeTrue(), "spec 14 needs the project of spec 6")
		text, isError := mcp.call(ctx, "delete_project", map[string]any{"project": mcpProject})
		Expect(isError).To(BeFalse(), "delete_project: %s", text)
		created = false
		Expect(WaitFor(ctx, "spec 14: the project is gone", 2*time.Minute, pollInterval, func(ctx context.Context) (bool, string) {
			text, isError := mcp.call(ctx, "get_project", map[string]any{"project": mcpProject})
			return isError, "get_project still answers: " + truncate(text, 200)
		})).To(Succeed())
	})
	It("spec 15: the agent creates a sandbox, writes and runs a file in it, reads its output and deletes it", func() {
		Expect(mcp).ToNot(BeNil(), "spec 15 needs the session of spec 5")
		// The create names an image only where the deployment runs one: the firecracker driver
		// boots its own root filesystem and refuses it (getloopscale/loop-sandbox#107).
		status, caps, err := CurlJSON(ctx, env, http.MethodGet, env.AppBaseURL+"/v1/capabilities", engineJWT, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK), "GET /v1/capabilities: %v", caps)
		images, err := sandboxImagesFrom(caps)
		Expect(err).ToNot(HaveOccurred())
		sb := mcp.mustCall(ctx, "create_sandbox", images.createBody(map[string]any{"ttl_seconds": 600, "metadata": map[string]any{"journey": "mcp-platform"}}))
		id, _ := sb["id"].(string)
		Expect(id).To(HavePrefix("sbx_"), "create_sandbox: %v", sb)
		DeferCleanup(func() { cleanupCall(mcp, "delete_sandbox", map[string]any{"sandbox_id": id}) })

		mcp.mustCall(ctx, "write_file", map[string]any{"sandbox_id": id, "path": "/workspace/probe.py",
			"content": "open('/workspace/out.txt', 'w').write('" + marker + "')\nprint('" + marker + "')\n"})
		run := mcp.mustCall(ctx, "run_command", map[string]any{"sandbox_id": id, "command": []string{"python3", "/workspace/probe.py"}})
		Expect(run["exit_code"]).To(BeEquivalentTo(0), "run_command: %v", run)
		Expect(run["stdout"]).To(ContainSubstring(marker))

		failed := mcp.mustCall(ctx, "run_command", map[string]any{"sandbox_id": id, "command": []string{"sh", "-c", "exit 7"}})
		Expect(failed["exit_code"]).To(BeEquivalentTo(7), "a failing command is a result with its exit code: %v", failed)

		read := mcp.mustCall(ctx, "read_file", map[string]any{"sandbox_id": id, "path": "/workspace/out.txt"})
		Expect(read["content"]).To(Equal(marker))
		Expect(read["encoding"]).To(Equal("utf8"))

		listed, isError := mcp.call(ctx, "list_sandboxes", map[string]any{})
		Expect(isError).To(BeFalse(), "list_sandboxes: %s", listed)
		Expect(listed).To(ContainSubstring(id))

		text, isError := mcp.call(ctx, "delete_sandbox", map[string]any{"sandbox_id": id})
		Expect(isError).To(BeFalse(), "delete_sandbox: %s", text)
		Expect(WaitFor(ctx, "spec 15: the sandbox is gone", time.Minute, pollInterval, func(ctx context.Context) (bool, string) {
			text, isError := mcp.call(ctx, "get_sandbox", map[string]any{"sandbox_id": id})
			if isError {
				return true, ""
			}
			return strings.Contains(text, `"deleted"`) || strings.Contains(text, `"killed"`), "get_sandbox still answers: " + truncate(text, 200)
		})).To(Succeed())
	})

	It("spec 16: the agent publishes an artifact, the page serves its content, and delete_artifact removes it", func() {
		Expect(mcp).ToNot(BeNil(), "spec 16 needs the session of spec 5")
		page := "<!doctype html><title>MCP probe</title><p>" + marker + "</p>"
		art := mcp.mustCall(ctx, "publish_artifact", map[string]any{"title": "MCP probe " + marker,
			"files": []map[string]any{{"path": "index.html", "content": page}}})
		id, _ := art["id"].(string)
		Expect(id).To(HavePrefix("art-"), "publish_artifact: %v", art)
		DeferCleanup(func() { cleanupCall(mcp, "delete_artifact", map[string]any{"id": id}) })

		engine := strings.TrimRight(env.CloudBaseURL, "/") + "/engine/api/v1/artifacts/" + id + "/view"
		status, _, raw := artifactRequest(ctx, env, http.MethodGet, engine, engineJWT, "", nil)
		Expect(status).To(Equal(http.StatusOK), "the author's view of the artifact: %s", truncate(string(raw), 300))
		var view artifactView
		Expect(json.Unmarshal(raw, &view)).To(Succeed())
		status, _, raw = artifactRequest(ctx, env, http.MethodGet, view.ContentURL, "", "", nil)
		Expect(status).To(Equal(http.StatusOK))
		Expect(string(raw)).To(ContainSubstring(marker))

		text, isError := mcp.call(ctx, "delete_artifact", map[string]any{"id": id})
		Expect(isError).To(BeFalse(), "delete_artifact: %s", text)
		_, isError = mcp.call(ctx, "get_artifact", map[string]any{"id": id})
		Expect(isError).To(BeTrue(), "get_artifact still finds the deleted artifact")
	})

	It("spec 17: a registered client cannot update its registration to lift the registration rules", func() {
		status, answer := registerNamedMCPClient(ctx, env, "staging-validate mcp-update-probe")
		Expect(status).To(Equal(http.StatusCreated), "POST /oauth2/register: %v", answer["error_description"])
		id, _ := answer["client_id"].(string)
		registrationToken, _ := answer["registration_access_token"].(string)
		Expect(id).ToNot(BeEmpty())
		Expect(registrationToken).ToNot(BeEmpty(), "the registration answer carries no registration_access_token")
		clientURL := env.AuthBaseURL + "/oauth2/register/" + url.PathEscape(id)
		DeferCleanup(func() {
			status, _, err := CurlJSONHonoringRateLimit(context.Background(), env, http.MethodDelete, clientURL, registrationToken, nil, registrationRateLimitWait)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusNoContent), "DELETE of the probe client")
		})

		// What a client gave itself through Hydra's RFC 7592 update on staging (loop-console#839).
		update, err := json.Marshal(map[string]any{
			"client_name":                "staging-validate mcp-update-probe",
			"redirect_uris":              []string{mcpRedirectURI},
			"grant_types":                []string{"authorization_code", "refresh_token", "client_credentials"},
			"response_types":             []string{"code", "token"},
			"token_endpoint_auth_method": "private_key_jwt",
			"jwks_uri":                   "https://example.com/jwks.json",
			"audience":                   []string{endpoint},
			"scope":                      "openid offline_access admin",
			"authorization_code_grant_access_token_lifespan": "720h",
		})
		Expect(err).ToNot(HaveOccurred())
		status, refusal, err := CurlJSONHonoringRateLimit(ctx, env, http.MethodPut, clientURL, registrationToken, update, registrationRateLimitWait)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusMethodNotAllowed), "PUT %s answered %d: %v (loop-console#839)", "/oauth2/register/<id>", status, refusal["error_description"])

		status, stored, err := CurlJSONHonoringRateLimit(ctx, env, http.MethodGet, clientURL, registrationToken, nil, registrationRateLimitWait)
		Expect(err).ToNot(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK), "GET of the probe client")
		Expect(stringsOf(stored["grant_types"])).To(ConsistOf("authorization_code", "refresh_token"))
		Expect(stringsOf(stored["response_types"])).To(ConsistOf("code"))
		Expect(stored["token_endpoint_auth_method"]).To(Equal("none"))
		Expect(stored["jwks_uri"]).To(Or(BeNil(), Equal("")))
		Expect(stringsOf(stored["audience"])).To(BeEmpty())
		Expect(stored["authorization_code_grant_access_token_lifespan"]).ToNot(Equal("720h0m0s"))
	})
})
