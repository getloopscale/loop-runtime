// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package artifacts

import (
	"strings"
	"testing"
	"time"
)

var testKey = DeriveContentKey("a secret the API already holds")

func TestContentTokenNamesTheVersionItWasIssuedFor(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	want := ContentRef{TenantID: "acme", ArtifactID: "art-0123456789abcdef", Version: 3}

	token := SignContentToken(testKey, want, now.Add(time.Hour))
	got, err := VerifyContentToken(testKey, token, now)
	if err != nil {
		t.Fatalf("a fresh token was refused: %v", err)
	}
	if got != want {
		t.Errorf("token opened %+v, want %+v", got, want)
	}
}

func TestContentTokenExpires(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	token := SignContentToken(testKey, ContentRef{TenantID: "acme", ArtifactID: "art-0123456789abcdef", Version: 1}, now)
	if _, err := VerifyContentToken(testKey, token, now.Add(time.Second)); err == nil {
		t.Fatal("an expired token was accepted")
	}
}

func TestContentTokenRefusesAnyChange(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	token := SignContentToken(testKey, ContentRef{TenantID: "acme", ArtifactID: "art-0123456789abcdef", Version: 1}, now.Add(time.Hour))

	other := DeriveContentKey("another secret")
	if _, err := VerifyContentToken(other, token, now); err == nil {
		t.Error("a token signed with another key was accepted")
	}
	payload, sig, _ := strings.Cut(token, ".")
	flipped := []byte(payload)
	flipped[len(flipped)/2] ^= 1
	if _, err := VerifyContentToken(testKey, string(flipped)+"."+sig, now); err == nil {
		t.Error("a token with an altered payload was accepted")
	}
	for _, bad := range []string{"", ".", "abc", payload, "." + sig} {
		if _, err := VerifyContentToken(testKey, bad, now); err == nil {
			t.Errorf("malformed token %q was accepted", bad)
		}
	}
}

func TestContentTokenIsSafeInAPathSegment(t *testing.T) {
	token := SignContentToken(testKey, ContentRef{TenantID: "acme/../x", ArtifactID: "art-0123456789abcdef", Version: 1},
		time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC))
	if strings.ContainsAny(token, "/?#%+= ") {
		t.Errorf("token %q has characters that change meaning in a URL path", token)
	}
}

func TestObjectKeyKeepsEachVersionApart(t *testing.T) {
	ref := ContentRef{TenantID: "acme", ArtifactID: "art-0123456789abcdef", Version: 2}
	if got, want := ObjectKey(ref, "data/x.csv"), "artifacts/acme/art-0123456789abcdef/v2/data/x.csv"; got != want {
		t.Errorf("ObjectKey = %q, want %q", got, want)
	}
	if got, want := ArtifactPrefix("acme", "art-0123456789abcdef"), "artifacts/acme/art-0123456789abcdef/"; got != want {
		t.Errorf("ArtifactPrefix = %q, want %q", got, want)
	}
}
