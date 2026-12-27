// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// clustercredential-create.sh is the one constructor of a cell's ClusterCredential +
// kubeconfig Secret. The local and drill bootstrap libraries used to build their own
// heredoc copies, and the copies disagreed: the drill copy labelled with
// loop-runtime.dev/cell-id + loop-runtime.dev/drill instead of runtime.getloopscale.com/cell (which the multi-cell
// runbook selects on) and set no spec.tls. These tests drive the constructor in
// DRY_RUN mode — it renders instead of applying — so they need no cluster.

const ccCreate = "../../helmfile/scripts/lib/clustercredential-create.sh"

func writeKubeconfig(t *testing.T, server string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	body := "apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: " + server + "\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return p
}

func renderCC(t *testing.T, env []string, args ...string) (map[string]map[string]any, string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{ccCreate}, args...)...)
	cmd.Env = append(os.Environ(), append([]string{"DRY_RUN=true"}, env...)...)
	out, err := cmd.Output()
	docs := map[string]map[string]any{}
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var d map[string]any
		if decErr := dec.Decode(&d); decErr != nil {
			break
		}
		if d != nil {
			docs[d["kind"].(string)] = d
		}
	}
	return docs, string(out), err
}

func field(t *testing.T, doc map[string]any, path ...string) any {
	t.Helper()
	var cur any = doc
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %q is not a mapping", path, p)
		}
		cur = m[p]
	}
	return cur
}

func TestClusterCredentialCreateRendersTheCanonicalLabelSet(t *testing.T) {
	// Arrange
	kc := writeKubeconfig(t, "https://10.0.0.5:6443")

	// Act
	docs, out, err := renderCC(t, []string{
		"INGRESS_DOMAIN=loop-runtime.local", "TLS_INSECURE=true", "MANAGED_BY=bootstrap-cell-cc",
	}, "cell-0", "cell-0", kc)

	// Assert
	if err != nil {
		t.Fatalf("dry run failed: %v\n%s", err, out)
	}
	cc, ok := docs["ClusterCredential"]
	if !ok {
		t.Fatalf("no ClusterCredential rendered:\n%s", out)
	}
	labels := field(t, cc, "metadata", "labels").(map[string]any)
	want := map[string]string{
		"runtime.getloopscale.com/cell":           "cell-0",
		"runtime.getloopscale.com/ingress-domain": "loop-runtime.local",
		"app.kubernetes.io/managed-by":            "bootstrap-cell-cc",
	}
	for k, v := range want {
		if labels[k] != v {
			t.Errorf("label %s = %v, want %s", k, labels[k], v)
		}
	}
	if field(t, cc, "spec", "tls", "insecure") != true {
		t.Errorf("spec.tls.insecure = %v, want true", field(t, cc, "spec", "tls", "insecure"))
	}
	if field(t, cc, "spec", "apiServer") != "https://10.0.0.5:6443" {
		t.Errorf("spec.apiServer = %v, want the kubeconfig server", field(t, cc, "spec", "apiServer"))
	}
	if _, ok := docs["Secret"]; !ok {
		t.Errorf("no kubeconfig Secret rendered")
	}
}

func TestClusterCredentialCreateHonoursAnExplicitAPIServer(t *testing.T) {
	// Arrange — the API server comes from the caller, not from the kubeconfig.
	kc := writeKubeconfig(t, "https://internal:6443")

	// Act
	docs, out, err := renderCC(t, []string{"API_SERVER=https://abc.k8s.ondigitalocean.com"},
		"cell-1", "cell-1", kc)

	// Assert
	if err != nil {
		t.Fatalf("dry run failed: %v\n%s", err, out)
	}
	if got := field(t, docs["ClusterCredential"], "spec", "apiServer"); got != "https://abc.k8s.ondigitalocean.com" {
		t.Errorf("spec.apiServer = %v, want the explicit API_SERVER", got)
	}
}

func TestClusterCredentialCreateRejectsAnInvalidTLSInsecureValue(t *testing.T) {
	// Arrange
	kc := writeKubeconfig(t, "https://10.0.0.5:6443")

	// Act
	_, out, err := renderCC(t, []string{"TLS_INSECURE=yes"}, "cell-0", "cell-0", kc)

	// Assert — a usage error (exit 1) naming the value, not "fail: command not found" (127).
	var exitErr *exec.ExitError
	if err == nil {
		t.Fatalf("TLS_INSECURE=yes was accepted:\n%s", out)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		exitErr = ee
	}
	if exitErr == nil || exitErr.ExitCode() != 1 {
		t.Fatalf("exit = %v, want usage error 1", err)
	}
	if !strings.Contains(string(exitErr.Stderr), "TLS_INSECURE must be 'true' or 'false'") {
		t.Errorf("stderr does not name the bad value: %s", exitErr.Stderr)
	}
}

// ARGOCD_SHARD pins the cell to one Argo CD application controller through the credential.
func TestClusterCredentialCreateRendersTheArgoCDShard(t *testing.T) {
	kc := writeKubeconfig(t, "https://cell-1.example.com")
	docs, out, err := renderCC(t, []string{"ARGOCD_SHARD=2"}, "cell-1", "cell-1", kc)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	spec, _ := docs["ClusterCredential"]["spec"].(map[string]any)
	if spec["argoCDShard"] != 2 {
		t.Errorf("spec.argoCDShard = %v, want 2\n%s", spec["argoCDShard"], out)
	}
	docs, out, err = renderCC(t, nil, "cell-1", "cell-1", kc)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	if _, ok := docs["ClusterCredential"]["spec"].(map[string]any)["argoCDShard"]; ok {
		t.Errorf("no ARGOCD_SHARD must leave spec.argoCDShard unset\n%s", out)
	}
	if _, out, err = renderCC(t, []string{"ARGOCD_SHARD=two"}, "cell-1", "cell-1", kc); err == nil {
		t.Errorf("ARGOCD_SHARD=two must be refused\n%s", out)
	}
}

// DELIVERY says how the cell's releases reach it; the API places new tenants only on GitOps
// cells. It is always written, so the credential states it rather than leaning on the CRD's
// default, and a value the CRD would refuse is refused before anything is applied.
func TestClusterCredentialCreateRendersTheCellDelivery(t *testing.T) {
	kc := writeKubeconfig(t, "https://cell-1.example.com")
	for env, want := range map[string]string{"": "GitOps", "DELIVERY=GitOps": "GitOps", "DELIVERY=Operator": "Operator"} {
		var vars []string
		if env != "" {
			vars = []string{env}
		}
		if want == "Operator" {
			// An Operator cell names its registry writer (TestClusterCredentialCreateNamesTheRegistryWriterOfAnOperatorCell).
			vars = append(vars, "REGISTRY_WRITER_KUBECONFIG="+kc)
		}
		docs, out, err := renderCC(t, vars, "cell-1", "cell-1", kc)
		if err != nil {
			t.Fatalf("%q: render: %v\n%s", env, err, out)
		}
		if got := field(t, docs["ClusterCredential"], "spec", "delivery"); got != want {
			t.Errorf("%q: spec.delivery = %v, want %s\n%s", env, got, want, out)
		}
	}
	if _, out, err := renderCC(t, []string{"DELIVERY=operator"}, "cell-1", "cell-1", kc); err == nil {
		t.Errorf("DELIVERY=operator must be refused: the CRD's enum is GitOps or Operator\n%s", out)
	}
}

// A cell that delivers by operator is reached as its registry writer: its credential names
// the writer's Secret, and the constructor refuses the cell without one, and a writer for a
// GitOps cell. A dry run prints no credential: both Secrets render with their data redacted.
func TestClusterCredentialCreateNamesTheRegistryWriterOfAnOperatorCell(t *testing.T) {
	kc := writeKubeconfig(t, "https://10.0.0.5:6443")
	writer := filepath.Join(t.TempDir(), "writer.yaml")
	if err := os.WriteFile(writer, []byte("apiVersion: v1\nkind: Config\nusers:\n- name: w\n  user:\n    token: writer-token-must-not-print\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, out, err := renderCC(t, []string{"DELIVERY=Operator", "REGISTRY_WRITER_KUBECONFIG=" + writer}, "cell-1", "cell-1", kc)
	if err != nil {
		t.Fatalf("dry run failed: %v\n%s", err, out)
	}
	if strings.Contains(out, "writer-token-must-not-print") || strings.Contains(out, "d3JpdGVyLXRva2Vu") {
		t.Fatalf("the dry run printed the registry writer's kubeconfig:\n%s", out)
	}
	if !strings.Contains(out, "name: cell-1-registry-writer-kubeconfig\n  namespace: loop-runtime-system") {
		t.Errorf("no Secret cell-1-registry-writer-kubeconfig in loop-runtime-system rendered:\n%s", out)
	}
	docs, _, _ := renderCC(t, []string{"DELIVERY=Operator", "REGISTRY_WRITER_KUBECONFIG=" + writer}, "cell-1", "cell-1", kc)
	ref, _ := field(t, docs["ClusterCredential"], "spec", "registryWriter", "secretRef").(map[string]any)
	if ref["name"] != "cell-1-registry-writer-kubeconfig" || ref["namespace"] != "loop-runtime-system" {
		t.Errorf("spec.registryWriter.secretRef is %v, want loop-runtime-system/cell-1-registry-writer-kubeconfig", ref)
	}

	for name, env := range map[string][]string{
		"an Operator cell without a writer": {"DELIVERY=Operator"},
		"a GitOps cell with a writer":       {"DELIVERY=GitOps", "REGISTRY_WRITER_KUBECONFIG=" + writer},
	} {
		if _, out, err := renderCC(t, env, "cell-1", "cell-1", kc); err == nil {
			t.Errorf("%s: the dry run succeeded, want a refusal:\n%s", name, out)
		}
	}
}
