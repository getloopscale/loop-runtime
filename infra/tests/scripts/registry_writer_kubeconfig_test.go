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

const writerKubeconfigScript = "../../helmfile/scripts/lib/registry-writer-kubeconfig.sh"

// fakeCellKubectl is a kubectl whose cell has the writer's ServiceAccount when `hasWriter`
// and issues `token` for it; `config view` reads the kubeconfig it is given, as kubectl does.
func fakeCellKubectl(t *testing.T, token string, hasWriter bool) string {
	t.Helper()
	bin := t.TempDir()
	sa := "echo serviceaccount/loop-runtime-cell-registry-writer"
	if !hasWriter {
		sa = "exit 1"
	}
	body := "#!/usr/bin/env bash\n" +
		"kc=$KUBECONFIG; [[ $1 == --kubeconfig ]] && kc=$2\n" +
		"case \"$*\" in\n" +
		"  *\"get serviceaccount loop-runtime-cell-registry-writer\"*) " + sa + " ;;\n" +
		"  *\"create token loop-runtime-cell-registry-writer --duration=24h\"*) echo " + token + " ;;\n" +
		"  *\"config view --minify --raw -o jsonpath\"*) sed -n 's/^ *certificate-authority-data: //p' \"$kc\" ;;\n" +
		"  *\"config view --minify -o jsonpath\"*) sed -n 's/^ *server: //p' \"$kc\" ;;\n" +
		"  *) echo \"unexpected kubectl $*\" >&2; exit 2 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// The writer's kubeconfig carries the token the cell issued, at the server and CA of the
// cell's scoped kubeconfig (the address core reaches the cell at, not the admin's), is
// readable by its owner alone, and the token is printed nowhere.
func TestRegistryWriterKubeconfigReachesTheCellWhereItsCredentialDoes(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "admin.yaml")
	scoped := filepath.Join(dir, "scoped.yaml")
	out := filepath.Join(dir, "writer.yaml")
	if err := os.WriteFile(admin, []byte("clusters:\n- cluster:\n    server: https://127.0.0.1:6443\n    certificate-authority-data: YWRtaW4=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scoped, []byte("clusters:\n- cluster:\n    server: https://cell-1.internal:443\n    certificate-authority-data: c2NvcGVk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const token = "issued-writer-token"
	cmd := exec.Command("bash", writerKubeconfigScript, "cell-1", admin, scoped, out)
	cmd.Env = append(os.Environ(), "PATH="+fakeCellKubectl(t, token, true)+":"+os.Getenv("PATH"))
	printed, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("registry-writer-kubeconfig.sh: %v\n%s", err, printed)
	}
	if strings.Contains(string(printed), token) {
		t.Fatalf("the script printed the token:\n%s", printed)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the writer kubeconfig has mode %o, want 600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var kc struct {
		Clusters []struct {
			Cluster map[string]string `yaml:"cluster"`
		} `yaml:"clusters"`
		Users []struct {
			User map[string]string `yaml:"user"`
		} `yaml:"users"`
	}
	if err := yaml.Unmarshal(raw, &kc); err != nil {
		t.Fatalf("the writer kubeconfig does not parse: %v\n%s", err, raw)
	}
	if len(kc.Clusters) != 1 || kc.Clusters[0].Cluster["server"] != "https://cell-1.internal:443" || kc.Clusters[0].Cluster["certificate-authority-data"] != "c2NvcGVk" {
		t.Errorf("the writer kubeconfig names clusters %v, want the scoped kubeconfig's server and CA", kc.Clusters)
	}
	if len(kc.Users) != 1 || kc.Users[0].User["token"] != token {
		t.Errorf("the writer kubeconfig's user is %v, want the token the cell issued", kc.Users)
	}
}

// A cell without the writer's ServiceAccount (the admission policies chart not installed)
// is refused, with no kubeconfig left behind.
func TestRegistryWriterKubeconfigRefusesACellWithoutTheWriter(t *testing.T) {
	dir := t.TempDir()
	kc := filepath.Join(dir, "kc.yaml")
	if err := os.WriteFile(kc, []byte("clusters:\n- cluster:\n    server: https://cell-1.internal:443\n    certificate-authority-data: c2NvcGVk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "writer.yaml")
	cmd := exec.Command("bash", writerKubeconfigScript, "cell-1", kc, kc, out)
	cmd.Env = append(os.Environ(), "PATH="+fakeCellKubectl(t, "unused", false)+":"+os.Getenv("PATH"))
	printed, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the script succeeded for a cell without the writer:\n%s", printed)
	}
	if !strings.Contains(string(printed), "loop-runtime-admission-policies") {
		t.Errorf("the refusal does not name the chart to install:\n%s", printed)
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Error("the refused run left a kubeconfig behind")
	}
}
