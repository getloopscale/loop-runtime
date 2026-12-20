// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scripts

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// registerBuild runs argocd-register.sh for build against a kubectl that keeps the manifest
// it is asked to apply, and returns that Secret's stringData.
func registerBuild(t *testing.T, shard string) (map[string]string, string, error) {
	t.Helper()
	dir := t.TempDir()
	ca := base64.StdEncoding.EncodeToString([]byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"))
	kc := filepath.Join(dir, "build.kubeconfig")
	if err := os.WriteFile(kc, []byte("apiVersion: v1\nkind: Config\nclusters:\n- name: b\n  cluster:\n    server: https://build.example.com\n    certificate-authority-data: "+ca+"\nusers:\n- name: u\n  user:\n    token: scoped-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "manifest.yaml")
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte("#!/usr/bin/env bash\ncat >"+manifest+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRootFromTests(t), "infra", "helmfile", "scripts", "lib", "argocd-register.sh"), "build", kc)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "KUBECTL_CONTEXT=core", "ARGOCD_SHARD="+shard)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, string(out), err
	}
	raw, readErr := os.ReadFile(manifest)
	if readErr != nil {
		t.Fatalf("no manifest applied: %v\n%s", readErr, out)
	}
	var secret struct {
		StringData map[string]string `yaml:"stringData"`
	}
	if err := yaml.Unmarshal(raw, &secret); err != nil {
		t.Fatalf("manifest is not YAML: %v\n%s", err, raw)
	}
	return secret.StringData, string(raw), nil
}

// ARGOCD_SHARD pins the build cluster to one Argo CD application controller (#1002).
func TestArgoCDRegisterWritesTheShard(t *testing.T) {
	data, raw, err := registerBuild(t, "0")
	if err != nil {
		t.Fatalf("argocd-register.sh: %v\n%s", err, raw)
	}
	if data["shard"] != "0" || data["server"] != "https://build.example.com" {
		t.Errorf("stringData shard %q server %q, want 0 and https://build.example.com\n%s", data["shard"], data["server"], raw)
	}
	data, raw, err = registerBuild(t, "")
	if err != nil {
		t.Fatalf("argocd-register.sh without a shard: %v\n%s", err, raw)
	}
	if _, ok := data["shard"]; ok {
		t.Errorf("no ARGOCD_SHARD must write no shard\n%s", raw)
	}
	if _, out, err := registerBuild(t, "first"); err == nil {
		t.Errorf("ARGOCD_SHARD=first must be refused\n%s", out)
	}
}
