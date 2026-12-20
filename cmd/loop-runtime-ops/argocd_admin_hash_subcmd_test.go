// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"bytes"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// Argo CD keeps its admin password as a bcrypt hash in argocd-secret (admin.password). The
// platform secret seed asks for the hash of the password it generated, so the two are a pair.
func TestArgoCDAdminHashIsABcryptOfThePasswordOnStdin(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runArgoCDAdminHash(nil, strings.NewReader("s3cret-password\n"), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	hash := strings.TrimSpace(out.String())
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("s3cret-password")); err != nil {
		t.Fatalf("%q is not a bcrypt hash of the password: %v", hash, err)
	}
	if strings.Contains(out.String()+errOut.String(), "s3cret-password") {
		t.Fatal("the password was printed")
	}
}

// --check <hash> answers whether a stored hash still belongs to the password, so the seed
// regenerates the hash when an operator rotated the password.
func TestArgoCDAdminHashChecksAStoredHash(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("one"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := runArgoCDAdminHash([]string{"--check", string(hash)}, strings.NewReader("one"), &out, &errOut); code != 0 {
		t.Errorf("the matching password: exit %d, want 0", code)
	}
	if code := runArgoCDAdminHash([]string{"--check", string(hash)}, strings.NewReader("two"), &out, &errOut); code != 1 {
		t.Errorf("another password: exit %d, want 1", code)
	}
}

func TestArgoCDAdminHashRefusesAnEmptyPassword(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := runArgoCDAdminHash(nil, strings.NewReader("\n"), &out, &errOut); code == 0 {
		t.Fatalf("an empty password was hashed: %q", out.String())
	}
}
