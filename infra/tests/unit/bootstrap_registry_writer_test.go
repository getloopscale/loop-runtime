// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// writerToken is the token the fake cell issues to the registry writer: no output of the
// bootstrap may carry it.
const writerToken = "eyJhbGciOiJSUzI1NiJ9.registry-writer-token-must-not-print.c2ln"

// bootstrapDryRun runs post-core with the real clustercredential-create.sh and
// registry-writer-kubeconfig.sh, the first in DRY_RUN, against a fake kubectl whose cells
// issue writerToken. It returns what the run printed, stdout and stderr together.
func bootstrapDryRun(t *testing.T, env ...string) string {
	t.Helper()
	root := t.TempDir()
	scripts := filepath.Join(root, "infra", "helmfile", "scripts")
	lib := filepath.Join(scripts, "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cmd", "loop-runtime-ops"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(repoRoot(), "infra", "helmfile", "scripts")
	for _, name := range []string{"bootstrap-aws-clusters.sh", "lib/clustercredential-create.sh", "lib/registry-writer-kubeconfig.sh"} {
		b, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		writeExec(t, filepath.Join(scripts, name), string(b))
	}
	writeExec(t, filepath.Join(lib, "argocd-register.sh"), "#!/usr/bin/env bash\n")
	// scoped-kubeconfig.sh <cluster> <admin> <out>: the GitOps identity's kubeconfig.
	writeExec(t, filepath.Join(lib, "scoped-kubeconfig.sh"), "#!/usr/bin/env bash\n"+
		"printf 'apiVersion: v1\\nkind: Config\\nclusters:\\n- name: c\\n  cluster:\\n    server: https://%s.example:443\\n' \"$1\" >\"$3\"\n")

	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(bin, "kubectl"), "#!/usr/bin/env bash\n"+
		"case \"$*\" in\n"+
		"  *\"get statefulset argocd-application-controller\"*) echo 3 ;;\n"+
		"  *\"get serviceaccount loop-runtime-cell-registry-writer\"*) echo serviceaccount/loop-runtime-cell-registry-writer ;;\n"+
		"  *\"config view --minify --raw -o jsonpath\"*) echo Y2EtYnVuZGxl ;;\n"+
		"  *\"config view --minify -o jsonpath\"*) echo https://cell.example:443 ;;\n"+
		"  *\"create token loop-runtime-cell-registry-writer --duration=24h\"*) echo "+writerToken+" ;;\n"+
		"  *\"cluster-info\"*) ;;\n"+
		"  *) cat >/dev/null 2>&1 || true; echo apiVersion: v1 ;;\n"+
		"esac\n")
	writeExec(t, filepath.Join(bin, "go"), "#!/usr/bin/env bash\nwhile [[ $# -gt 0 ]]; do if [[ $1 == -o ]]; then printf '#!/usr/bin/env bash\\n' >\"$2\"; chmod +x \"$2\"; fi; shift; done\n")

	cmd := exec.Command("bash", filepath.Join(scripts, "bootstrap-aws-clusters.sh"), "post-core")
	cmd.Env = append(append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CELL_CONTEXTS=cell-0 cell-1", "DRY_RUN=true"), env...)
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bootstrap-aws-clusters.sh post-core: %v\n%s", err, out)
	}
	return string(out)
}

// renderedDocs decodes the manifests a dry run printed, by kind and name.
func renderedDocs(t *testing.T, out string) map[string]map[string]any {
	t.Helper()
	docs := map[string]map[string]any{}
	for _, part := range strings.Split(out, "\n---\n") {
		start := strings.Index(part, "apiVersion: ")
		if start < 0 {
			continue
		}
		// The scripts' log lines, on stderr, follow a manifest with no separator.
		doc := part[start:]
		if end := strings.Index(doc, "\n["); end >= 0 {
			doc = doc[:end]
		}
		var d map[string]any
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			continue
		}
		kind, _ := d["kind"].(string)
		meta, _ := d["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		if kind != "" && name != "" {
			docs[kind+"/"+name] = d
		}
	}
	return docs
}

// An Operator cell's credential names the Secret of its registry writer, which the bootstrap
// writes from a token the cell issues; a GitOps cell's names none. Staging's cells: cell-1
// delivers by operator, cell-0 through GitOps.
func TestPostCoreGivesEachOperatorCellARegistryWriter(t *testing.T) {
	out := bootstrapDryRun(t, "OPERATOR_CELLS=cell-1")
	if strings.Contains(out, writerToken) {
		t.Fatalf("the post-core run printed the registry writer's token:\n%s", out)
	}
	docs := renderedDocs(t, out)

	writer, ok := docs["Secret/cell-1-registry-writer-kubeconfig"]
	if !ok {
		t.Fatalf("no Secret cell-1-registry-writer-kubeconfig rendered; documents: %v", docNames(docs))
	}
	if data, _ := writer["data"].(map[string]any); data["kubeconfig"] != "REDACTED" {
		t.Errorf("the dry run renders the writer Secret's data as %v, want it REDACTED", data["kubeconfig"])
	}
	cc := docs["ClusterCredential/cell-1"]
	spec, _ := cc["spec"].(map[string]any)
	ref, _ := digDoc(spec, "registryWriter", "secretRef").(map[string]any)
	if spec["delivery"] != "Operator" || ref["name"] != "cell-1-registry-writer-kubeconfig" || ref["namespace"] != "loop-runtime-system" {
		t.Errorf("cell-1's ClusterCredential has delivery %v and registryWriter.secretRef %v, want Operator and loop-runtime-system/cell-1-registry-writer-kubeconfig", spec["delivery"], ref)
	}

	gitops := docs["ClusterCredential/cell-0"]
	gspec, _ := gitops["spec"].(map[string]any)
	if gspec["delivery"] != "GitOps" || gspec["registryWriter"] != nil {
		t.Errorf("cell-0's ClusterCredential has delivery %v and registryWriter %v, want GitOps and none", gspec["delivery"], gspec["registryWriter"])
	}
	if _, ok := docs["Secret/cell-0-registry-writer-kubeconfig"]; ok {
		t.Error("the bootstrap rendered a registry writer Secret for cell-0, a GitOps cell")
	}
}

func digDoc(m map[string]any, path ...string) any {
	var cur any = m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

func docNames(m map[string]map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
