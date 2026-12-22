// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package teamshttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
)

// fakeInviteStore records the invites the handler writes, revokes and forgets.
type fakeInviteStore struct {
	invited   []fakeInvite
	forgotten []string
	invites   []ports.TeamInviteInfo
	revoked   map[string]bool
	inviteErr error
	forgetErr error
}

type fakeInvite struct {
	tenantID, email, role, invitedBy string
	expiresAt                        time.Time
}

func (f *fakeInviteStore) InviteMember(_ context.Context, tenantID, email, role, invitedBy string, expiresAt time.Time) (ports.TeamInviteInfo, error) {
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

func (f *fakeInviteStore) ForgetInvite(_ context.Context, _ string, email string) error {
	f.forgotten = append(f.forgotten, email)
	return f.forgetErr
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
	if lifetime := got.expiresAt.Sub(before); lifetime < InviteLifetime-time.Minute || lifetime > InviteLifetime+time.Minute {
		t.Fatalf("invite expires in %s, want %s", lifetime, InviteLifetime)
	}
	var answer map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if answer["status"] != "invited" || answer["email"] != "new.person@example.com" || answer["invite_id"] != "inv-1" || answer["expires_at"] == "" {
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
	for _, email := range []string{"no-at-sign", "two@@example.com", "a b@example.com", "@example.com", "someone@"} {
		invites := &fakeInviteStore{}
		h := NewTeamHandler(&fakeTeamStore{}).WithInvites(invites)
		body, _ := json.Marshal(map[string]string{"email": email, "role": "member"})

		w := postMember(t, h, string(body))

		if w.Code != http.StatusBadRequest || len(invites.invited) != 0 {
			t.Errorf("%q: want 400 and no invite, got %d and %d invites", email, w.Code, len(invites.invited))
		}
	}
}

// A person who has a user is added directly, and the invite that held their seat goes.
func TestTeams_Add_KnownAddressIsAddedAndItsInviteForgotten(t *testing.T) {
	invites := &fakeInviteStore{}
	store := &fakeTeamStore{byEmail: map[string]*TeamUserInfo{"known@example.com": {ID: "kratos-known", Username: "known"}}}
	h := NewTeamHandler(store).WithInvites(invites)

	w := postMember(t, h, `{"email":"Known@Example.com","role":"member"}`)

	if w.Code != http.StatusCreated || store.addedUserID != "kratos-known" {
		t.Fatalf("want 201 adding kratos-known, got %d adding %q", w.Code, store.addedUserID)
	}
	if len(invites.invited) != 0 {
		t.Fatalf("a known address must not be invited; invites = %+v", invites.invited)
	}
	if len(invites.forgotten) != 1 || invites.forgotten[0] != "known@example.com" {
		t.Fatalf("forgotten = %v, want the normalized address", invites.forgotten)
	}
}

func TestTeams_Add_FailsWhenTheInviteCannotBeWritten(t *testing.T) {
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(&fakeInviteStore{inviteErr: errors.New("connection reset")})

	if w := postMember(t, h, `{"email":"new@example.com","role":"member"}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", w.Code)
	}
}

func TestTeams_List_ShowsThePendingInvites(t *testing.T) {
	invites := &fakeInviteStore{invites: []ports.TeamInviteInfo{{ID: "inv-1", Email: "new@example.com", Role: "member"}}}
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(invites)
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
}

func revoke(t *testing.T, h *TeamHandler, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/teams/invites/"+id, nil)
	req = routestest.WithAuth(req, routestest.DefaultUserContext())
	req = routestest.WithChiParam(req, "inviteID", id)
	w := httptest.NewRecorder()
	h.RevokeInvite(w, req)
	return w
}

func TestTeams_RevokeInvite(t *testing.T) {
	h := NewTeamHandler(&fakeTeamStore{}).WithInvites(&fakeInviteStore{revoked: map[string]bool{"inv-1": true}})

	if w := revoke(t, h, "inv-1"); w.Code != http.StatusNoContent {
		t.Fatalf("revoking a pending invite: want 204, got %d", w.Code)
	}
	if w := revoke(t, h, "inv-2"); w.Code != http.StatusNotFound {
		t.Fatalf("revoking an invite the team does not have: want 404, got %d", w.Code)
	}
}
