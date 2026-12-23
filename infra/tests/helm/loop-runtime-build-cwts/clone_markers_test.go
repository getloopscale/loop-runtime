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

// stepScript renders the chart and returns the script the named template runs.
func stepScript(t *testing.T, name string) string {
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
			if tpl.Name == name {
				require.Len(t, tpl.Container.Command, 3, "%s runs `sh -c <script>`", name)
				return tpl.Container.Command[2]
			}
		}
	}
	t.Fatalf("no %s template rendered", name)
	return ""
}

// fakeBuildObject stands in for build-object: a get writes "archive" to the --file it
// is given when FAKE_STATUS is 0, a put records its arguments, and both exit with
// FAKE_STATUS (3 is "the object does not exist").
const fakeBuildObject = `echo "$*" >>"$FAKE_ROOT/calls"
file=""; while [ $# -gt 0 ]; do [ "$1" = --file ] && file="$2"; shift; done
[ "$FAKE_STATUS" = 0 ] && [ -n "$file" ] && [ ! -e "$file" ] && printf archive >"$file"
exit "$FAKE_STATUS"`

// runStep runs a step's script with stand-ins for the tools of the runner image and
// returns its output and the build-object calls it made.
func runStep(t *testing.T, name, status string, workspaceFiles map[string]string) (string, string, error) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "workspace"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "volume"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "tmp"), 0o755))
	for rel, content := range workspaceFiles {
		path := filepath.Join(root, "workspace", rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	tools := map[string]string{
		"sleep":        "exit 0",
		"build-object": fakeBuildObject,
		// The real command is proved in api/tests/integration; here it only has to run.
		"source-unpack": `mkdir -p "$FAKE_ROOT/volume/source" && echo app >"$FAKE_ROOT/volume/source/server.js"`,
	}
	for tool, body := range tools {
		require.NoError(t, os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	}
	script := strings.NewReplacer("/workspace", root+"/workspace", "/volume", root+"/volume", "/tmp/", root+"/tmp/").Replace(stepScript(t, name))
	// Argo fills these in before the pod starts.
	script = strings.NewReplacer("{{inputs.parameters.tenant-id}}", "tn-1", "{{inputs.parameters.project-id}}", "pr-1",
		"{{inputs.parameters.cache-key}}", "node-modules", "{{inputs.parameters.cache-key-suffix}}", "",
		"{{inputs.parameters.cache-dirs}}", "node_modules",
		"{{inputs.parameters.source-object}}", "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0",
		"{{inputs.parameters.source-digest}}", "d1", "{{inputs.parameters.source-size}}", "7").Replace(script)
	run := exec.Command("bash", "-c", script)
	// EKS injects the IRSA role and token into the pod of the default (irsa) release.
	run.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_ROOT="+root, "FAKE_STATUS="+status,
		"AWS_ROLE_ARN=arn:aws:iam::000000000000:role/build", "AWS_WEB_IDENTITY_TOKEN_FILE="+root+"/token")
	out, err := run.CombinedOutput()
	calls, _ := os.ReadFile(filepath.Join(root, "calls"))
	return string(out), string(calls), err
}

func TestCloneRepoWritesTheLinesTheLogsTabShows(t *testing.T) {
	out, calls, err := runStep(t, "clone-repo", "0", nil)
	require.NoErrorf(t, err, "clone-repo failed:\n%s", out)
	require.Contains(t, out, `::loop-runtime:: phase=clone step=clone-repo level=info msg="Fetch source starting"`)
	require.Contains(t, out, `::loop-runtime:: phase=clone step=clone-repo level=info msg="Source fetched and verified: 7 bytes"`)
	require.Contains(t, calls, "get --bucket loop-runtime-builds --key tn-1/source/sha256/d1/0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0.tar.gz --file ")
}

func TestCloneRepoSaysTheSourceCouldNotBeFetched(t *testing.T) {
	for _, status := range []string{"1", "3"} {
		out, _, err := runStep(t, "clone-repo", status, nil)
		require.Errorf(t, err, "clone-repo passed without a source archive (build-object exit %s):\n%s", status, out)
		require.Contains(t, out, `::loop-runtime:: phase=clone step=clone-repo level=error msg="The source of this build could not be downloaded"`)
	}
}

func TestCacheRestoreReadsTheKeyTheSaveWrites(t *testing.T) {
	lock := map[string]string{"package-lock.json": "{}", "node_modules/a/index.js": "x"}
	out, saved, err := runStep(t, "save-cache", "0", lock)
	require.NoErrorf(t, err, "save-cache failed:\n%s", out)
	require.Contains(t, out, "Cache saved to tn-1/pr-1/node-modules-")
	require.Regexp(t, `^put --bucket loop-runtime-build-cache --key tn-1/cache/deps/tn-1/pr-1/node-modules-[0-9a-f]{12}\.tar\.gz --file `, saved)

	// The fake archive is not a tarball: extraction fails, and the build goes on.
	out, restored, err := runStep(t, "restore-cache", "0", lock)
	require.NoErrorf(t, err, "restore-cache failed:\n%s", out)
	require.Contains(t, out, "Cache extraction failed")
	require.True(t, strings.HasPrefix(restored, "get --bucket loop-runtime-build-cache "), restored)
	require.Equal(t, strings.Fields(saved)[4], strings.Fields(restored)[4], "restore reads the key save wrote")
}

func TestCacheRestoreTreatsAMissingObjectAsAMissAndAFailureAsNonFatal(t *testing.T) {
	out, _, err := runStep(t, "restore-cache", "3", nil)
	require.NoErrorf(t, err, "a cache miss must not fail the build:\n%s", out)
	require.Contains(t, out, "Cache miss")

	out, _, err = runStep(t, "restore-cache", "1", nil)
	require.NoErrorf(t, err, "a failed restore must not fail the build:\n%s", out)
	require.Contains(t, out, "Cache restore failed (exit 1)")
	require.NotContains(t, out, "Cache miss")
}

func TestCacheSaveFailureIsNonFatalAndSaysSo(t *testing.T) {
	out, _, err := runStep(t, "save-cache", "1", map[string]string{"node_modules/a/index.js": "x"})
	require.NoErrorf(t, err, "a failed cache save must not fail the build:\n%s", out)
	require.Contains(t, out, "Cache save failed")
	require.NotContains(t, out, "Cache saved to")
}
