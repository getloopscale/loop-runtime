// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifacts

import "testing"

func artifact(visibility Visibility, invites ...string) Artifact {
	return Artifact{ID: "art-0123456789abcdef", TenantID: "acme", AuthorID: "user-ana", Visibility: visibility, Invites: invites, Version: 1}
}

func TestPrivateArtifactOpensOnlyForItsAuthor(t *testing.T) {
	r := artifact(VisibilityPrivate)
	if !CanView(r, &Viewer{UserID: "user-ana", TenantID: "acme"}) {
		t.Error("the author could not open a private artifact")
	}
	for name, v := range map[string]*Viewer{
		"a teammate in the same tenant":      {UserID: "user-bia", TenantID: "acme", Email: "bia@acme.dev"},
		"the same user id in another tenant": {UserID: "user-ana", TenantID: "globex"},
		"an anonymous visitor":               nil,
	} {
		if CanView(r, v) {
			t.Errorf("%s opened a private artifact", name)
		}
	}
}

func TestInvitedArtifactOpensForTheInvitedEmailsInAnyTenant(t *testing.T) {
	r := artifact(VisibilityInvited, "bia@globex.dev")
	if !CanView(r, &Viewer{UserID: "user-bia", TenantID: "globex", Email: "Bia@Globex.dev"}) {
		t.Error("an invited email (in another case) could not open the artifact")
	}
	if CanView(r, &Viewer{UserID: "user-caio", TenantID: "acme", Email: "caio@acme.dev"}) {
		t.Error("a teammate who was not invited opened the artifact")
	}
	if CanView(r, nil) {
		t.Error("an anonymous visitor opened an invited artifact")
	}
	if CanView(artifact(VisibilityPrivate, "bia@globex.dev"), &Viewer{UserID: "user-bia", TenantID: "globex", Email: "bia@globex.dev"}) {
		t.Error("an invite kept granting access after the artifact went back to private")
	}
}

func TestPublicArtifactOpensForAnyone(t *testing.T) {
	if !CanView(artifact(VisibilityPublic), nil) {
		t.Error("an anonymous visitor could not open a public artifact")
	}
}

func TestArtifactWithoutContentOpensForNobody(t *testing.T) {
	r := artifact(VisibilityPublic)
	r.Version = 0
	if CanView(r, &Viewer{UserID: "user-ana", TenantID: "acme"}) {
		t.Error("an artifact with no published version was opened")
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
