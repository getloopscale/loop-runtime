// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Early access waves: an account granted in the console's first wave
// (EARLY_ACCESS_FIRST_WAVE, getloopscale/loop-console#879) gets limits above its plan's, read
// from account_limit_overrides; an account granted in the validation's own wave gets the
// plan's. The first wave's account creates teams up to its limit and is refused the next with
// that limit as max, and the other account is refused at the plan's. The first wave's owner
// then invites an address on no wave (getloopscale/loop-console#880): the person registers,
// is refused while the address is unverified, and once it is verified joins the inviting team
// alone, past the early access gate. The team's seats follow the account's limit too.
//
// The limits are read from GET /v1/billing, never written here: they are the console's.
// Everything the journey creates is removed at the end: the teams through
// DELETE /api/v1/tenants/{id}, and the identities through the Kratos admin API.
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=early-access-waves
// LIVE pre-conditions: LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT names the console's cluster and
// LOOP_RUNTIME_DOGFOOD_KRATOS_ADMIN_URL its Kratos admin API (infra/validate/validate.sh
// sets both).

package dogfood

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// waveAccount is an identity the journey registers, and every team it owns.
type waveAccount struct {
	email    string
	identity string
	browser  *Browser
	teams    []string
}

// token exchanges the account's session for a token naming the team it acts in.
func (a *waveAccount) token(ctx context.Context, env Env) string {
	return memberToken(ctx, a.browser, env)
}

// newWaveAccount registers a new identity granted in wave and gives it its first team. The
// account is stored in *slot before anything is created, and each thing it holds as soon as
// it exists, so the cleanup finds whatever a failure left behind.
func newWaveAccount(ctx context.Context, env Env, wave, label string, slot **waveAccount) {
	password, err := NewPassword()
	Expect(err).ToNot(HaveOccurred())
	a := &waveAccount{email: SinkAddress(label, time.Now())}
	*slot = a
	var answer Response
	a.browser, answer, err = SignUpInWave(ctx, env, wave, a.email, password)
	Expect(err).ToNot(HaveOccurred())
	Expect(answer.Status).To(Equal(http.StatusOK), "registration of %s: %s", label, answer.Body)
	a.identity, err = a.browser.IdentityID(ctx, env)
	Expect(err).ToNot(HaveOccurred())
	a.teams = []string{teamOf(ctx, env, a.token(ctx, env))}
}

// usageLimit is the limit GET /v1/billing gives the token's team for metric, and how much
// of it is used. A metric with no limit fails the journey: every metric here has one.
func usageLimit(ctx context.Context, env Env, token, metric string) (limit, used int) {
	status, billing, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/v1/billing", token, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(status).To(Equal(http.StatusOK), "GET /v1/billing: %v", billing)
	usage, _ := billing["usage"].(map[string]any)
	entry, _ := usage[metric].(map[string]any)
	max, ok := entry["limit"].(float64)
	Expect(ok).To(BeTrue(), "GET /v1/billing gives %s no limit: %v", metric, entry)
	current, _ := entry["used"].(float64)
	return int(max), int(current)
}

// expectPlanLimit checks a 402 names metric and max.
func expectPlanLimit(status int, answer map[string]any, metric string, max int) {
	Expect(status).To(Equal(http.StatusPaymentRequired), "want the plan limit of %s: %v", metric, answer)
	Expect(answer["code"]).To(Equal("PLAN_LIMIT_EXCEEDED"), "%v", answer)
	Expect(answer["limit"]).To(Equal(metric), "%v", answer)
	Expect(answer["max"]).To(BeEquivalentTo(max), "%v", answer)
}

// createTeam asks the console for a new team of the token's account.
func createTeam(ctx context.Context, env Env, token, name string) (int, map[string]any) {
	body, err := json.Marshal(map[string]string{"name": name})
	Expect(err).ToNot(HaveOccurred())
	status, answer, err := CurlJSONHonoringRateLimit(ctx, env, http.MethodPost, env.CloudBaseURL+"/v1/account/teams", token, body, time.Minute)
	Expect(err).ToNot(HaveOccurred())
	return status, answer
}

// invite asks the engine to add or invite email to the token's team.
func invite(ctx context.Context, env Env, token, email string) (int, map[string]any) {
	body, err := json.Marshal(map[string]string{"email": email, "role": "member"})
	Expect(err).ToNot(HaveOccurred())
	status, answer, err := CurlJSON(ctx, env, http.MethodPost, env.CloudBaseURL+"/engine/api/v1/teams/members", token, body)
	Expect(err).ToNot(HaveOccurred())
	return status, answer
}

// removeWaveAccount deletes every team of the account, each from a token acting in it, and
// then the identity. It goes on past a failure and returns every failure. The engine keeps
// a deleted team in pending_deletion for its grace period and then purges it.
func removeWaveAccount(ctx context.Context, env Env, a *waveAccount) []error {
	if a == nil {
		return nil
	}
	var failures []error
	for _, team := range a.teams {
		if err := deleteTeamAs(ctx, env, a, team); err != nil {
			failures = append(failures, fmt.Errorf("delete the team %s of %s: %w", team, a.email, err))
		}
	}
	if a.identity != "" {
		if err := DeleteIdentity(ctx, env.HTTPClient, KratosAdminURL(), a.identity); err != nil {
			failures = append(failures, fmt.Errorf("delete the identity of %s: %w", a.email, err))
		}
	}
	return failures
}

// seatsInUse is the seat count GET /v1/billing gives the token's team: members and pending
// invites.
func seatsInUse(ctx context.Context, env Env, token string) int {
	_, used := usageLimit(ctx, env, token, "seats")
	return used
}

// pendingInvites lists the addresses of the pending invites of the token's team.
func pendingInvites(ctx context.Context, env Env, token string) []string {
	status, body, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/engine/api/v1/teams/members", token, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(status).To(Equal(http.StatusOK), "GET /engine/api/v1/teams/members: %v", body)
	raw, ok := body["invites"].([]any)
	Expect(ok).To(BeTrue(), "the members list carries no invites: %v", body)
	var emails []string
	for _, entry := range raw {
		invite, _ := entry.(map[string]any)
		email, _ := invite["email"].(string)
		emails = append(emails, email)
	}
	return emails
}

// teamsOf is the teams GET /api/v1/auth/whoami lists for the token's user, by name, with
// the user's role in each.
func teamsOf(ctx context.Context, env Env, token string) map[string]string {
	status, body, err := CurlJSON(ctx, env, http.MethodGet, env.CloudBaseURL+"/engine/api/v1/auth/whoami", token, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(status).To(Equal(http.StatusOK), "GET /engine/api/v1/auth/whoami: %v", body)
	raw, ok := body["teams"].([]any)
	Expect(ok).To(BeTrue(), "whoami lists no teams: %v", body)
	teams := map[string]string{}
	for _, entry := range raw {
		team, _ := entry.(map[string]any)
		name, _ := team["name"].(string)
		role, _ := team["role"].(string)
		teams[name] = role
	}
	return teams
}

// deleteTeamAs switches the account to team, exchanges its session for a token acting there
// and deletes the team: the engine deletes only the team the token acts in.
func deleteTeamAs(ctx context.Context, env Env, a *waveAccount, team string) error {
	exchanged, err := a.browser.ExchangeSession(ctx, env)
	if err != nil {
		return err
	}
	token, _ := exchanged.JSON()["access_token"].(string)
	if token == "" {
		return fmt.Errorf("the session exchange answered HTTP %d", exchanged.Status)
	}
	body, err := json.Marshal(map[string]string{"name": team})
	if err != nil {
		return err
	}
	status, answer, err := CurlJSON(ctx, env, http.MethodPost, env.CloudBaseURL+"/engine/api/v1/auth/team/switch", token, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("switch to %s: HTTP %d %v", team, status, answer)
	}
	exchanged, err = a.browser.ExchangeSession(ctx, env)
	if err != nil {
		return err
	}
	token, _ = exchanged.JSON()["access_token"].(string)
	if token == "" {
		return fmt.Errorf("the session exchange after the switch answered HTTP %d", exchanged.Status)
	}
	return NewEngine(env, token).json(ctx, http.MethodDelete, "/api/v1/tenants/"+url.PathEscape(team), idempotencyKey(), nil, nil)
}

var _ = Describe("Early access waves", Label("live", "dogfood", "early-access-waves"), Ordered, func() {
	var (
		ctx         context.Context
		cancel      context.CancelFunc
		env         Env
		first       *waveAccount
		plain       *waveAccount
		invitee     *waveAccount
		firstLimits = map[string]int{}
		plainLimits = map[string]int{}
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey verifies an address and deletes the identities it creates", KratosAdminEnv)
		wave, err := FirstWave(ctx)
		Expect(err).ToNot(HaveOccurred())

		newWaveAccount(ctx, env, wave, "wave-first", &first)
		newWaveAccount(ctx, env, ValidationWave, "wave-plain", &plain)
		for _, metric := range []string{"tenants", "seats"} {
			firstLimits[metric], _ = usageLimit(ctx, env, first.token(ctx, env), metric)
			plainLimits[metric], _ = usageLimit(ctx, env, plain.token(ctx, env), metric)
		}
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed run still removes
		// what it created.
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Minute)
		defer stop()
		defer cancel()
		// The invitee owns no team: it joined first's, which first's cleanup deletes.
		failures := append(removeWaveAccount(cleanup, env, first), removeWaveAccount(cleanup, env, plain)...)
		if invitee != nil {
			invitee.teams = nil
			failures = append(failures, removeWaveAccount(cleanup, env, invitee)...)
		}
		Expect(failures).To(BeEmpty(), "the journey left what it created behind")
	})

	It("the first wave's account has more teams and seats than the plan gives the validation's", func() {
		Expect(firstLimits["tenants"]).To(BeNumerically(">", plainLimits["tenants"]), "teams: first wave %d, plan %d", firstLimits["tenants"], plainLimits["tenants"])
		Expect(firstLimits["seats"]).To(BeNumerically(">", plainLimits["seats"]), "seats: first wave %d, plan %d", firstLimits["seats"], plainLimits["seats"])
	})

	It("the first wave's account creates teams up to its limit and is refused the next with that max", func() {
		token := first.token(ctx, env)
		for n := len(first.teams) + 1; n <= firstLimits["tenants"]; n++ {
			status, answer := createTeam(ctx, env, token, fmt.Sprintf("wave team %d", n))
			Expect(status).To(Equal(http.StatusCreated), "team %d of %d: %v", n, firstLimits["tenants"], answer)
			id, _ := answer["id"].(string)
			Expect(id).To(HavePrefix("tn-"), "team %d: %v", n, answer)
			first.teams = append(first.teams, id)
		}
		status, answer := createTeam(ctx, env, token, "wave team over the limit")
		expectPlanLimit(status, answer, "tenants", firstLimits["tenants"])
	})

	It("the validation wave's account is refused at the plan's team limit", func() {
		token := plain.token(ctx, env)
		for n := len(plain.teams) + 1; n <= plainLimits["tenants"]; n++ {
			status, answer := createTeam(ctx, env, token, fmt.Sprintf("plain team %d", n))
			Expect(status).To(Equal(http.StatusCreated), "team %d of %d: %v", n, plainLimits["tenants"], answer)
			id, _ := answer["id"].(string)
			plain.teams = append(plain.teams, id)
		}
		status, answer := createTeam(ctx, env, token, "plain team over the limit")
		expectPlanLimit(status, answer, "tenants", plainLimits["tenants"])
	})

	It("an address on no wave, invited to the first wave's team, joins it once verified", func() {
		token := first.token(ctx, env)
		team := teamOf(ctx, env, token)
		Expect(team).To(Equal(first.teams[0]), "the first wave's token acts in its first team")
		invitee = &waveAccount{email: SinkAddress("wave-invitee", time.Now())}
		seatsBefore := seatsInUse(ctx, env, token)

		status, answer := invite(ctx, env, token, invitee.email)
		Expect(status).To(Equal(http.StatusAccepted), "invite %s: %v", invitee.email, answer)
		Expect(answer["status"]).To(Equal("invited"), "%v", answer)
		Expect(seatsInUse(ctx, env, token)).To(Equal(seatsBefore+1), "the pending invite takes one seat")
		Expect(pendingInvites(ctx, env, token)).To(ContainElement(invitee.email))

		password, err := NewPassword()
		Expect(err).ToNot(HaveOccurred())
		var registered Response
		invitee.browser, registered, err = Register(ctx, env, invitee.email, password)
		Expect(err).ToNot(HaveOccurred())
		Expect(registered.Status).To(Equal(http.StatusOK), "registration of the invitee: %s", registered.Body)
		invitee.identity, err = invitee.browser.IdentityID(ctx, env)
		Expect(err).ToNot(HaveOccurred())

		// The address is not verified yet: the invite is not accepted, and the address is on
		// no wave, so the gate refuses it.
		refused, err := invitee.browser.ExchangeSession(ctx, env)
		Expect(err).ToNot(HaveOccurred())
		Expect(refused.Status).To(Equal(http.StatusForbidden), "an unverified invitee got through: %s", refused.Body)
		Expect(refused.Body).To(ContainSubstring("EARLY_ACCESS_REQUIRED"))

		Expect(VerifyAddress(ctx, env.HTTPClient, KratosAdminURL(), invitee.identity)).To(Succeed())
		joined := invitee.token(ctx, env)
		Expect(teamOf(ctx, env, joined)).To(Equal(team), "the invitee does not act in the inviting team")
		Expect(usernameOf(ctx, env, token, invitee.email)).ToNot(BeEmpty())
		// The invite became the membership: the seat it held is the member's, not a second one.
		Expect(pendingInvites(ctx, env, token)).ToNot(ContainElement(invitee.email), "the accepted invite is still pending")
		Expect(seatsInUse(ctx, env, token)).To(Equal(seatsBefore+1), "the accepted invite and its member hold one seat")

		// The invitee is in the inviting team alone, with the role it was invited with, and the
		// engine refuses it the account's other teams.
		Expect(teamsOf(ctx, env, joined)).To(Equal(map[string]string{team: "member"}))
		for _, other := range first.teams[1:] {
			body, err := json.Marshal(map[string]string{"name": other})
			Expect(err).ToNot(HaveOccurred())
			status, answer, err := CurlJSON(ctx, env, http.MethodPost, env.CloudBaseURL+"/engine/api/v1/auth/team/switch", joined, body)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusForbidden), "switch to %s, a team the invitee was not invited to: %v", other, answer)
			Expect(answer["code"]).To(Equal("NOT_MEMBER"), "%v", answer)
		}
	})

	It("the first wave's team takes invites up to the account's seat limit and is refused the next with that max", func() {
		token := first.token(ctx, env)
		for n := seatsInUse(ctx, env, token) + 1; n <= firstLimits["seats"]; n++ {
			email := SinkAddress(fmt.Sprintf("wave-seat-%d", n), time.Now())
			status, answer := invite(ctx, env, token, email)
			Expect(status).To(Equal(http.StatusAccepted), "seat %d of %d: %v", n, firstLimits["seats"], answer)
		}
		Expect(seatsInUse(ctx, env, token)).To(Equal(firstLimits["seats"]), "billing counts members and pending invites as seats")
		status, answer := invite(ctx, env, token, SinkAddress("wave-seat-over", time.Now()))
		expectPlanLimit(status, answer, "seats", firstLimits["seats"])
	})
})
