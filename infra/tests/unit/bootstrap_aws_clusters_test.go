// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// infra/helmfile/scripts/bootstrap-aws-clusters.sh post-core runs against a fake kubectl,
// a fake go toolchain and recording copies of the lib/ scripts it calls.

// bootstrapRun runs the post-core phase in a copy of the scripts tree and returns, one per
// line, every lib/ script call it made ("<script> <args...>").
func bootstrapRun(t *testing.T) []string {
	t.Helper()
	return bootstrapRunWith(t, "3", "cell-0 cell-1")
}

// bootstrapRunWith runs post-core with Argo CD's application controllers at `replicas` and
// the cells in `cells`. Each recorded call ends with the ARGOCD_SHARD it was given.
func bootstrapRunWith(t *testing.T, replicas, cells string, env ...string) []string {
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
	src, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "bootstrap-aws-clusters.sh"))
	if err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(scripts, "bootstrap-aws-clusters.sh"), string(src))

	calls := filepath.Join(root, "calls.log")
	recorder := "#!/usr/bin/env bash\necho \"$(basename \"$0\") $* DELIVERY=${DELIVERY-unset} ARGOCD_SHARD=${ARGOCD_SHARD-unset}\" >>" + calls + "\n"
	for _, name := range []string{"argocd-register.sh", "clustercredential-create.sh"} {
		writeExec(t, filepath.Join(lib, name), recorder)
	}
	// scoped-kubeconfig.sh <cluster> <admin> <out>: writes the kubeconfig it is asked for.
	writeExec(t, filepath.Join(lib, "scoped-kubeconfig.sh"), "#!/usr/bin/env bash\necho scoped >\"$3\"\n")

	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(bin, "kubectl"), "#!/usr/bin/env bash\n"+
		"case \"$*\" in *\"get statefulset argocd-application-controller\"*) echo "+replicas+"; exit ;; esac\n"+
		"cat >/dev/null 2>&1 || true\necho apiVersion: v1\n")
	// go build -o <bin> .: leaves a loop-runtime-ops that does nothing.
	writeExec(t, filepath.Join(bin, "go"), "#!/usr/bin/env bash\nwhile [[ $# -gt 0 ]]; do if [[ $1 == -o ]]; then printf '#!/usr/bin/env bash\\n' >\"$2\"; chmod +x \"$2\"; fi; shift; done\n")

	cmd := exec.Command("bash", filepath.Join(scripts, "bootstrap-aws-clusters.sh"), "post-core")
	cmd.Env = append(append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CELL_CONTEXTS="+cells), env...)
	cmd.Stdin = strings.NewReader("")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap-aws-clusters.sh post-core: %v\n%s", err, out)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// Each cell is registered in Argo CD by the clustercredential controller from its
// ClusterCredential. A second registration by argocd-register.sh gives Argo CD two clusters
// with the same name, and no Application can resolve its destination.
func TestEveryCellIsRegisteredInArgoCDOnlyThroughItsClusterCredential(t *testing.T) {
	calls := bootstrapRun(t)
	for _, cell := range []string{"cell-0", "cell-1"} {
		var credential, register int
		for _, c := range calls {
			f := strings.Fields(c)
			if len(f) < 2 || f[1] != cell {
				continue
			}
			switch f[0] {
			case "clustercredential-create.sh":
				credential++
			case "argocd-register.sh":
				register++
			}
		}
		if credential != 1 || register != 0 {
			t.Errorf("%s: %d ClusterCredential and %d argocd-register.sh calls, want 1 and 0; calls:\n%s",
				cell, credential, register, strings.Join(calls, "\n"))
		}
	}
}

// The build cluster has no ClusterCredential, so argocd-register.sh stays its only registration.
func TestTheBuildClusterIsRegisteredInArgoCDByTheBootstrap(t *testing.T) {
	calls := bootstrapRun(t)
	for _, c := range calls {
		if strings.HasPrefix(c, "argocd-register.sh build ") {
			return
		}
	}
	t.Errorf("no argocd-register.sh call for build; calls:\n%s", strings.Join(calls, "\n"))
}

// writeExec writes an executable file.
func writeExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// opsPhaseRun runs one phase of bootstrap-aws-clusters.sh with a loop-runtime-ops that
// records, instead of doing, what it is asked: its arguments, CORE_CONTEXT and whether
// LOOP_RUNTIME_CELL_CONTEXT_PREFIX was set, and to what.
func opsPhaseRun(t *testing.T, phase string) string {
	t.Helper()
	root := t.TempDir()
	scripts := filepath.Join(root, "infra", "helmfile", "scripts")
	if err := os.MkdirAll(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cmd", "loop-runtime-ops"), 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "bootstrap-aws-clusters.sh"))
	if err != nil {
		t.Fatal(err)
	}
	writeExec(t, filepath.Join(scripts, "bootstrap-aws-clusters.sh"), string(src))
	calls := filepath.Join(root, "calls.log")
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	opsRecorder := `#!/usr/bin/env bash
echo "loop-runtime-ops prefix=${LOOP_RUNTIME_CELL_CONTEXT_PREFIX-unset} core=${CORE_CONTEXT-unset} $*" >>` + calls + `
`
	opsFile := filepath.Join(root, "ops-recorder")
	if err := os.WriteFile(opsFile, []byte(opsRecorder), 0o644); err != nil {
		t.Fatal(err)
	}
	// go build -o <bin> .: leaves the recorder as loop-runtime-ops.
	writeExec(t, filepath.Join(bin, "go"), "#!/usr/bin/env bash\nwhile [[ $# -gt 0 ]]; do if [[ $1 == -o ]]; then cp "+opsFile+" \"$2\"; chmod +x \"$2\"; fi; shift; done\n")

	cmd := exec.Command("bash", filepath.Join(scripts, "bootstrap-aws-clusters.sh"), phase)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap-aws-clusters.sh %s: %v\n%s", phase, err, out)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// The broker-tokens phase seeds one secret-fetch broker token per cell (`loop-runtime-ops
// seed broker`) through the contexts this script names after the cell ids, not through
// the k3d ones the seed defaults to.
func TestBrokerTokensAreSeededThroughContextsNamedAfterTheCells(t *testing.T) {
	if got := opsPhaseRun(t, "broker-tokens"); got != "loop-runtime-ops prefix= core=core seed broker" {
		t.Errorf("broker-tokens ran %q, want `seed broker` with LOOP_RUNTIME_CELL_CONTEXT_PREFIX set empty and CORE_CONTEXT=core", got)
	}
}

// The data-plane-keys phase gives loop-console the address and platform-admin key of every
// data-plane service it fronts (`loop-runtime-ops seed data-plane-admin-keys`), then gives
// loopprompt its looptrace span export key (`seed loopprompt-span-export`), on the core
// cluster, where the services and loop-console run.
func TestDataPlaneKeysPhaseSeedsTheConsoleKeysOnTheCoreCluster(t *testing.T) {
	want := "loop-runtime-ops prefix=unset core=core seed data-plane-admin-keys\n" +
		"loop-runtime-ops prefix=unset core=core seed loopprompt-span-export"
	if got := opsPhaseRun(t, "data-plane-keys"); got != want {
		t.Errorf("data-plane-keys ran %q, want %q", got, want)
	}
}

// shardsOf maps each cluster the bootstrap registers in Argo CD to the shard it was given.
func shardsOf(t *testing.T, calls []string) map[string]string {
	t.Helper()
	shards := map[string]string{}
	for _, c := range calls {
		f := strings.Fields(c)
		if len(f) < 2 || (f[0] != "argocd-register.sh" && f[0] != "clustercredential-create.sh") {
			continue
		}
		shards[f[1]] = strings.TrimPrefix(f[len(f)-1], "ARGOCD_SHARD=")
	}
	return shards
}

// Every cluster is pinned to one Argo CD application controller. Left to the sharding
// algorithm, two controllers disagreed on cell-1's shard and none reconciled it (#1002).
// The capacity rule: a shard is below the controllers' replica count, and while there are no
// more clusters than replicas each cluster has a controller of its own. Past that, clusters
// share controllers in turn (index mod replicas); raise the replicas in
// infra/helm/argocd/values.yaml before a controller holds more than it can reconcile.
func TestEveryClusterIsPinnedToItsOwnArgoCDController(t *testing.T) {
	shards := shardsOf(t, bootstrapRunWith(t, "3", "cell-0 cell-1"))
	want := map[string]string{"build": "0", "cell-0": "1", "cell-1": "2"}
	for cluster, shard := range want {
		if shards[cluster] != shard {
			t.Errorf("%s: shard %q, want %q; all: %v", cluster, shards[cluster], shard, shards)
		}
	}
}

func TestShardsStayBelowTheControllerReplicasWhenClustersOutnumberThem(t *testing.T) {
	shards := shardsOf(t, bootstrapRunWith(t, "2", "cell-0 cell-1 cell-2"))
	want := map[string]string{"build": "0", "cell-0": "1", "cell-1": "0", "cell-2": "1"}
	for cluster, shard := range want {
		if shards[cluster] != shard {
			t.Errorf("%s: shard %q, want %q; all: %v", cluster, shards[cluster], shard, shards)
		}
	}
}

// OPERATOR_CELLS names the cells the cell operator delivers; each one's ClusterCredential says
// so, and every other cell's says GitOps, so the API never places a new tenant on them.
func TestTheOperatorCellsAreRegisteredWithOperatorDelivery(t *testing.T) {
	calls := bootstrapRunWith(t, "3", "cell-0 cell-1", "OPERATOR_CELLS=cell-1")
	delivery := map[string]string{}
	for _, c := range calls {
		f := strings.Fields(c)
		if len(f) < 2 || f[0] != "clustercredential-create.sh" {
			continue
		}
		for _, v := range f {
			if strings.HasPrefix(v, "DELIVERY=") {
				delivery[f[1]] = strings.TrimPrefix(v, "DELIVERY=")
			}
		}
	}
	if delivery["cell-0"] != "GitOps" || delivery["cell-1"] != "Operator" {
		t.Fatalf("delivery = %v, want cell-0 GitOps and cell-1 Operator; calls:\n%s", delivery, strings.Join(calls, "\n"))
	}
}

// A name in OPERATOR_CELLS that is not one of the cells would leave the cell meant for the
// operator on GitOps without a word: the bootstrap refuses it.
func TestAnOperatorCellOutsideTheCellsIsRefused(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(repoRoot(), "infra", "helmfile", "scripts", "bootstrap-aws-clusters.sh")
	cmd := exec.Command("bash", src, "post-core")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CELL_CONTEXTS=cell-0 cell-1", "OPERATOR_CELLS=cell-7")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "cell-7") {
		t.Fatalf("OPERATOR_CELLS=cell-7 with cells cell-0 cell-1: err %v, want a refusal naming cell-7\n%s", err, out)
	}
}
