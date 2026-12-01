// SPDX-License-Identifier: Apache-2.0
// Copyright 2025-2026 The LoopRuntime Authors

package reports

import "testing"

func report(visibility Visibility, invites ...string) Report {
	return Report{ID: "rpt-0123456789abcdef", TenantID: "acme", AuthorID: "user-ana", Visibility: visibility, Invites: invites, Version: 1}
}

func TestPrivateReportOpensOnlyForItsAuthor(t *testing.T) {
	r := report(VisibilityPrivate)
	if !CanView(r, &Viewer{UserID: "user-ana", TenantID: "acme"}) {
		t.Error("the author could not open a private report")
	}
	for name, v := range map[string]*Viewer{
		"a teammate in the same tenant":      {UserID: "user-bia", TenantID: "acme", Email: "bia@acme.dev"},
		"the same user id in another tenant": {UserID: "user-ana", TenantID: "globex"},
		"an anonymous visitor":               nil,
	} {
		if CanView(r, v) {
			t.Errorf("%s opened a private report", name)
		}
	}
}

func TestInvitedReportOpensForTheInvitedEmailsInAnyTenant(t *testing.T) {
	r := report(VisibilityInvited, "bia@globex.dev")
	if !CanView(r, &Viewer{UserID: "user-bia", TenantID: "globex", Email: "Bia@Globex.dev"}) {
		t.Error("an invited email (in another case) could not open the report")
	}
	if CanView(r, &Viewer{UserID: "user-caio", TenantID: "acme", Email: "caio@acme.dev"}) {
		t.Error("a teammate who was not invited opened the report")
	}
	if CanView(r, nil) {
		t.Error("an anonymous visitor opened an invited report")
	}
	if CanView(report(VisibilityPrivate, "bia@globex.dev"), &Viewer{UserID: "user-bia", TenantID: "globex", Email: "bia@globex.dev"}) {
		t.Error("an invite kept granting access after the report went back to private")
	}
}

func TestPublicReportOpensForAnyone(t *testing.T) {
	if !CanView(report(VisibilityPublic), nil) {
		t.Error("an anonymous visitor could not open a public report")
	}
}

func TestReportWithoutContentOpensForNobody(t *testing.T) {
	r := report(VisibilityPublic)
	r.Version = 0
	if CanView(r, &Viewer{UserID: "user-ana", TenantID: "acme"}) {
		t.Error("a report with no published version was opened")
	}
}

func TestInviteListNormalisesAndRefusesBadEmails(t *testing.T) {
	got, err := NormaliseInvites([]string{" Bia@Globex.dev ", "bia@globex.dev", "caio@acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "bia@globex.dev" || got[1] != "caio@acme.dev" {
		t.Errorf("NormaliseInvites = %v, want [bia@globex.dev caio@acme.dev]", got)
	}
	for _, bad := range []string{"", "not-an-email", "Bia <bia@globex.dev>", "a@b", "x@@y.dev"} {
		if _, err := NormaliseInvites([]string{bad}); err == nil {
			t.Errorf("NormaliseInvites accepted %q", bad)
		}
	}
	many := make([]string, MaxInvites+1)
	for i := range many {
		many[i] = "user" + itoa(i) + "@acme.dev"
	}
	if _, err := NormaliseInvites(many); err == nil {
		t.Errorf("NormaliseInvites accepted %d emails; the limit is %d", len(many), MaxInvites)
	}
}

func TestVisibilityParsesOnlyTheThreeModes(t *testing.T) {
	for _, s := range []string{"private", "invited", "public"} {
		if _, err := ParseVisibility(s); err != nil {
			t.Errorf("ParseVisibility(%q) refused: %v", s, err)
		}
	}
	for _, s := range []string{"", "Public", "team", "unlisted"} {
		if _, err := ParseVisibility(s); err == nil {
			t.Errorf("ParseVisibility(%q) accepted", s)
		}
	}
}
