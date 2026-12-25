//go:build helm_render

package loopruntimebuildcwts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// A redeploy that reuses the image runs clone-repo and nothing else. The Logs tab of a build
// shows only the lines Promtail labels from a `::loop-runtime::` marker, and clone-repo wrote
// none: on staging, build-d6738997d026226a succeeded and its Logs tab was empty.

// cloneScript renders the chart and returns the script clone-repo runs.
func cloneScript(t *testing.T) string {
	t.Helper()
	for _, doc := range chartrender.SplitYAMLByKind(renderAll(t), "ClusterWorkflowTemplate") {
		var cwt struct {
			Spec struct {
				Templates []struct {
					Name      string `json:"name"`
					Container struct {
						Command []string `json:"command"`
					} `json:"container"`
				} `json:"templates"`
			} `json:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(doc), &cwt))
		for _, tpl := range cwt.Spec.Templates {
			if tpl.Name == "clone-repo" {
				require.Len(t, tpl.Container.Command, 3, "clone-repo runs `sh -c <script>`")
				return tpl.Container.Command[2]
			}
		}
	}
	t.Fatal("no clone-repo template rendered")
	return ""
}

// runClone runs the script with stand-ins for the tools of the clone image. mcStatus is
// what `mc cp` exits with.
func runClone(t *testing.T, mcStatus string) (string, error) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "volume"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "tmp"), 0o755))
	tools := map[string]string{
		"sleep": "exit 0",
		"mc":    `case "$1" in cp) [ "$FAKE_MC_STATUS" = 0 ] && printf archive >"$FAKE_ROOT/tmp/source.tar.gz"; exit "$FAKE_MC_STATUS" ;; esac; exit 0`,
		// The real command is proved in api/tests/integration; here it only has to run.
		"source-unpack": `mkdir -p "$FAKE_ROOT/volume/source" && echo app >"$FAKE_ROOT/volume/source/server.js"`,
	}
	for name, body := range tools {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	}
	script := strings.NewReplacer("/volume", root+"/volume", "/tmp/", root+"/tmp/").Replace(cloneScript(t))
	// Argo fills these in before the pod starts.
	script = strings.NewReplacer("{{inputs.parameters.tenant-id}}", "tn-1", "{{inputs.parameters.build-id}}", "ch-1",
		"{{inputs.parameters.source-digest}}", "d1", "{{inputs.parameters.source-object}}", "0f3a9c1e-7b2d",
		"{{inputs.parameters.source-size}}", "7").Replace(script)
	run := exec.Command("bash", "-c", script)
	run.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_ROOT="+root, "FAKE_MC_STATUS="+mcStatus,
		// The pod reads the object store's address and keys from its environment.
		"MINIO_ENDPOINT=http://store.invalid", "AWS_ACCESS_KEY_ID=k", "AWS_SECRET_ACCESS_KEY=s")
	out, err := run.CombinedOutput()
	return string(out), err
}

func TestCloneRepoWritesTheLinesTheLogsTabShows(t *testing.T) {
	out, err := runClone(t, "0")
	require.NoErrorf(t, err, "clone-repo failed:\n%s", out)
	require.Contains(t, out, `::loop-runtime:: phase=clone step=clone-repo level=info msg="Fetch source starting"`)
	require.Contains(t, out, `::loop-runtime:: phase=clone step=clone-repo level=info msg="Source fetched and verified: 7 bytes"`)
}

func TestCloneRepoSaysTheSourceCouldNotBeFetched(t *testing.T) {
	out, err := runClone(t, "1")
	require.Errorf(t, err, "clone-repo passed without a source archive:\n%s", out)
	require.Contains(t, out, `::loop-runtime:: phase=clone step=clone-repo level=error msg="The source of this build could not be downloaded"`)
}
