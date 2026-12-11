// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package clusterrenameguard

import "testing"

func TestInCommentOnly_DecidesByTheLanguageParser(t *testing.T) {
	cases := []struct {
		path, content string
		want          bool
	}{
		{"pkg/vault/doc.go", "// official fork of hashicorp/vault/api.", true},
		{"pkg/vault/client.go", `addr := "https://vault.example"`, false},
		{"pkg/vault/client.go", "x := vault.New() // vault client", false},
		{"pkg/q/check_test.go", "  image: hashicorp/vault:1.18.0", false},
		{"charts/a/values.yaml", "# secrets via HashiCorp Vault", true},
		{"charts/a/values.yaml", "vault:", false},
		{"landscape.yml", "summary: AWS Secrets Manager, HashiCorp Vault", false},
		{"charts/a/values.yaml", "provider: vault # the vault provider", false},
		{"charts/a/values.yaml", "enabled: true # read from vault", true},
		{"schemas/a.json", `{"description":"a vault issuer"}`, false},
		{"infra/scripts/a.sh", "# vault is gone", false},
	}
	for _, c := range cases {
		if got := inCommentOnly(c.path, c.content, "vault"); got != c.want {
			t.Errorf("inCommentOnly(%q, %q) = %v, want %v", c.path, c.content, got, c.want)
		}
	}
}

func TestCheck_ACommentOnlyOccurrenceIsNotAsserted(t *testing.T) {
	root := t.TempDir()
	baseline := writeBaseline(t, root, Baseline{
		TreeSHA: "x",
		Generic: []Occurrence{{Path: "pkg/vault/doc.go", Token: "vault", Content: "// the HashiCorp Vault SDK"}},
	}, map[string]string{"pkg/vault/doc.go": "package vault\n"})
	out, err := Check(Config{RepoRoot: root, BaselinePath: baseline, SkipAncestryCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	if out.Checked != 0 || len(out.Failures) != 0 {
		t.Fatalf("outcome = %+v, want the comment occurrence skipped, not asserted", out)
	}
}
