// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package teamshttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	auditctx "github.com/getloopscale/loop-runtime/api/internal/middleware/audit"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/teams"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
)

// fakeInviteStore records the invites and members the handler writes and revokes.
type fakeInviteStore struct {
	invited   []fakeInvite
	added     []fakeInvite
	checks    []teams.SeatCheck
	invites   []ports.TeamInviteInfo
	revoked   map[string]bool
	inviteErr error
	addErr    error
}

type fakeInvite struct {
	tenantID, email, role, invitedBy string
	expiresAt                        time.Time
}

func (f *fakeInviteStore) InviteMember(_ context.Context, tenantID, email, role, invitedBy string, expiresAt time.Time, check teams.SeatCheck) (ports.TeamInviteInfo, error) {
	f.checks = append(f.checks, check)
	if f.inviteErr != nil {
		return ports.TeamInviteInfo{}, f.inviteErr
	}
	f.invited = append(f.invited, fakeInvite{tenantID, email, role, invitedBy, expiresAt})
	return ports.TeamInviteInfo{ID: "inv-1", Email: email, Role: role, ExpiresAt: expiresAt.UTC().Format(time.RFC3339)}, nil
}

func (f *fakeInviteStore) ListInvites(context.Context, string) ([]ports.TeamInviteInfo, error) {
	return f.invites, nil
}

func (f *fakeInviteStore) RevokeInvite(_ context.Context, _ string, id string) (bool, error) {
	return f.revoked[id], nil
}

func (f *fakeInviteStore) AddMemberTakingSeat(_ context.Context, tenantID, userID, email, role string, check teams.SeatCheck) error {
	f.checks = append(f.checks, check)
	if f.addErr != nil {
		return f.addErr
	}
	f.added = append(f.added, fakeInvite{tenantID: tenantID, email: email, role: role, invitedBy: userID})
	return nil
}

func postMember(t *testing.T, h *TeamHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/teams/members", bytes.NewBufferString(body))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	w := httptest.NewRecorder()
	h.Add(w, req)
	return w
}

// An address with no user gets an invite (loop-console#880): 202, the invite in the
// caller's team, normalized, from the caller, for the invite lifetime.
func TestTeams_Add_UnknownAddressIsInvited(t *testing.T) {
	invites := &fakeInviteStore{}
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(invites)
	before := time.Now()

	w := postMember(t, h, `{"email":"  New.Person@Example.COM ","role":"admin"}`)

	if w.Code != http.StatusAccepted {
		t.Fatalf("want 202, got %d body=%s", w.Code, w.Body.String())
	}
	if len(invites.invited) != 1 {
		t.Fatalf("invites written = %d, want 1", len(invites.invited))
	}
	got := invites.invited[0]
	if got.tenantID != "tn-test-123" || got.email != "new.person@example.com" || got.role != "admin" || got.invitedBy != "github-testuser" {
		t.Fatalf("invite = %+v; want the caller's team, the normalized address, the role and the caller", got)
	}
	const week = 7 * 24 * time.Hour
	if lifetime := got.expiresAt.Sub(before); lifetime < week-time.Minute || lifetime > week+time.Minute {
		t.Fatalf("invite expires in %s, want seven days", lifetime)
	}
	var answer map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if answer["status"] != "invited" || answer["email"] != "new.person@example.com" || answer["invite_id"] != "inv-1" || answer["expires_at"] == nil || answer["expires_at"] == "" {
		t.Fatalf("answer = %v; want status invited with the address, the invite id and the expiry", answer)
	}
}

// A username names a user, never an address: an unknown one is still not found.
func TestTeams_Add_UnknownUsernameIsNotInvited(t *testing.T) {
	invites := &fakeInviteStore{}
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(invites)

	w := postMember(t, h, `{"username":"ghost","role":"member"}`)

	if w.Code != http.StatusNotFound || len(invites.invited) != 0 {
		t.Fatalf("want 404 and no invite, got %d and %d invites", w.Code, len(invites.invited))
	}
}

func TestTeams_Add_RefusesAnInviteToAMalformedAddress(t *testing.T) {
	for _, email := range []string{"no-at-sign", "two@@example.com", "a b@example.com", "@example.com", "someone@",
		"ana@example..com", "ana@example.com,", "u@bücher.de", "a\fb@example.com", ".ana@example.com", "ana@localhost"} {
		invites := &fakeInviteStore{}
		h := NewTeamHandler(&fakeTeamStore{}).WithInvites(invites)
		body, _ := json.Marshal(map[string]string{"email": email, "role": "member"})

		w := postMember(t, h, string(body))

		if w.Code != http.StatusBadRequest || len(invites.invited) != 0 {
			t.Errorf("%q: want 400 and no invite, got %d and %d invites", email, w.Code, len(invites.invited))
		}
	}
}

// A person who has a user is added through the seat-taking store, by the address of their
// user, whichever way the request named them, so their pending invite hands over its seat.
func TestTeams_Add_KnownPersonTakesASeatByTheirOwnAddress(t *testing.T) {
	for name, body := range map[string]string{
		"by address":  `{"email":"Known@Example.com","role":"member"}`,
		"by username": `{"username":"known","role":"member"}`,
	} {
		invites := &fakeInviteStore{}
		user := &TeamUserInfo{ID: "kratos-known", Username: "known", Email: "Known@Example.com"}
		store := &fakeTeamStore{byEmail: map[string]*TeamUserInfo{"known@example.com": user}, user: user}
		h := NewTeamHandler(store).WithInvites(invites)

		w := postMember(t, h, body)

		if w.Code != http.StatusCreated {
			t.Fatalf("%s: want 201, got %d %s", name, w.Code, w.Body.String())
		}
		if len(invites.invited) != 0 || len(invites.added) != 1 {
			t.Fatalf("%s: invited %d, added %d; want one addition", name, len(invites.invited), len(invites.added))
		}
		if got := invites.added[0]; got.invitedBy != "kratos-known" || got.email != "known@example.com" || got.tenantID != "tn-test-123" {
			t.Fatalf("%s: added %+v; want the user, their normalized address, the caller's team", name, got)
		}
		if store.addedUserID != "" {
			t.Fatalf("%s: the addition went around the seat-taking store", name)
		}
	}
}

func TestTeams_Add_RefusesAUsernameAndAnAddressTogether(t *testing.T) {
	invites := &fakeInviteStore{}
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(invites)

	if w := postMember(t, h, `{"username":"alice","email":"bob@example.com","role":"member"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
	if len(invites.invited)+len(invites.added) != 0 {
		t.Fatal("nothing may be written for an ambiguous request")
	}
}

// The seat limit, checked in the store's transaction, answers the plan limit's 402 with
// the limit as max.
func TestTeams_Add_AnswersThePlanLimitWhenNoSeatIsLeft(t *testing.T) {
	full := &teams.SeatLimitError{Result: enforcement.LimitResult{Plan: "starter", Metric: "seats", Current: 3, Limit: 3}}
	user := &TeamUserInfo{ID: "kratos-known", Username: "known", Email: "known@example.com"}
	for name, c := range map[string]struct {
		store *fakeInviteStore
		body  string
	}{
		"invite":   {&fakeInviteStore{inviteErr: full}, `{"email":"new@example.com","role":"member"}`},
		"addition": {&fakeInviteStore{addErr: full}, `{"username":"known","role":"member"}`},
	} {
		check := func(context.Context, string, int) (enforcement.LimitResult, error) {
			return enforcement.LimitResult{}, nil
		}
		h := NewTeamHandler(&fakeTeamStore{user: user}).WithInvites(c.store).WithSeatLimit(check, "https://app.example.test/billing")

		w := postMember(t, h, c.body)

		if w.Code != http.StatusPaymentRequired {
			t.Fatalf("%s: want 402, got %d %s", name, w.Code, w.Body.String())
		}
		var answer map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		if answer["code"] != "PLAN_LIMIT_EXCEEDED" || answer["limit"] != "seats" || answer["max"] != float64(3) || answer["upgrade_url"] != "https://app.example.test/billing" {
			t.Fatalf("%s: answer = %v", name, answer)
		}
		if len(c.store.checks) != 1 || c.store.checks[0] == nil {
			t.Fatalf("%s: the store must get the seat check", name)
		}
	}
}

func TestTeams_Add_FailsWhenTheInviteCannotBeWritten(t *testing.T) {
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(&fakeInviteStore{inviteErr: errors.New("connection reset")})

	if w := postMember(t, h, `{"email":"new@example.com","role":"member"}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", w.Code)
	}
}

// A seat check that cannot read the plan answers 503 PLATFORM_DEGRADED, as the plan limit
// middleware did before the check moved into the store's transaction.
func TestTeams_Add_Answers503WhenTheSeatLimitCannotBeRead(t *testing.T) {
	degraded := fmt.Errorf("team store: %w", &loopruntimeerrors.LoopRuntimeError{
		Code:    loopruntimeerrors.ErrPlatformDegraded.Code,
		Message: "plan limits cannot be verified right now; retry shortly",
	})
	user := &TeamUserInfo{ID: "kratos-known", Username: "known", Email: "known@example.com"}
	for name, c := range map[string]struct {
		store *fakeInviteStore
		body  string
	}{
		"invite":   {&fakeInviteStore{inviteErr: degraded}, `{"email":"new@example.com","role":"member"}`},
		"addition": {&fakeInviteStore{addErr: degraded}, `{"username":"known","role":"member"}`},
	} {
		h := NewTeamHandler(&fakeTeamStore{user: user}).WithInvites(c.store)

		w := postMember(t, h, c.body)

		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "PLATFORM_DEGRADED") {
			t.Fatalf("%s: want 503 PLATFORM_DEGRADED, got %d %s", name, w.Code, w.Body.String())
		}
	}
}

// The person signed in and joined while the request ran: the address is a member's now.
func TestTeams_Add_AnswersConflictWhenTheAddressJoinedMeanwhile(t *testing.T) {
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(&fakeInviteStore{inviteErr: fmt.Errorf("invite: %w", teams.ErrAlreadyMember)})

	w := postMember(t, h, `{"email":"new@example.com","role":"member"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"ALREADY_MEMBER"`) {
		t.Fatalf("want 409 ALREADY_MEMBER, got %d %s", w.Code, w.Body.String())
	}
}

func TestTeams_List_ShowsThePendingInvites(t *testing.T) {
	invites := &fakeInviteStore{invites: []ports.TeamInviteInfo{{ID: "inv-1", Email: "new@example.com", Role: "member"}}}
	h := NewTeamHandler(&fakeTeamStore{members: []TeamMemberInfo{{Username: "owner", Role: "owner"}}}).WithInvites(invites)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/teams/members", nil)
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	w := httptest.NewRecorder()

	h.List(w, req)

	var answer struct {
		Members []TeamMemberInfo       `json:"members"`
		Invites []ports.TeamInviteInfo `json:"invites"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != http.StatusOK {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	if len(answer.Invites) != 1 || answer.Invites[0].Email != "new@example.com" {
		t.Fatalf("invites = %+v, want the pending invite", answer.Invites)
	}
	if len(answer.Members) != 1 {
		t.Fatalf("the list must keep its members: %s", w.Body.String())
	}
}

func revoke(t *testing.T, h *TeamHandler, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/teams/invites/"+id, nil)
	req = req.WithContext(auditctx.WithResourceIDSlot(req.Context()))
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "inviteID", id)
	w := httptest.NewRecorder()
	h.RevokeInvite(w, req)
	return w
}

func TestTeams_RevokeInvite(t *testing.T) {
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(&fakeInviteStore{revoked: map[string]bool{"inv-1": true}})

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/teams/invites/inv-1", nil)
	req = req.WithContext(auditctx.WithResourceIDSlot(req.Context()))
	req = routestest.WithChiParam(routestest.WithAuth(req, routestest.DefaultUserContext()), "inviteID", "inv-1")
	w := httptest.NewRecorder()
	h.RevokeInvite(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("revoking a pending invite: want 204, got %d", w.Code)
	}
	if got := auditctx.GetResourceID(req.Context()); got != "invite:inv-1" {
		t.Fatalf("audit resource id = %q, want invite:inv-1", got)
	}
	if w := revoke(t, h, "inv-2"); w.Code != http.StatusNotFound {
		t.Fatalf("revoking an invite the team does not have: want 404, got %d", w.Code)
	}
}
