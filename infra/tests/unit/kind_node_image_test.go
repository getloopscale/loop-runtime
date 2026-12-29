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

// The kind cell boots from a node image that already holds every image images.lock pins
// (infra/tests/kind/operator-apply/node-image.sh, published by kind-node-image.yml). Its tag names
// its inputs, so an image built for an older lock is never booted for a newer one, and install.sh
// falls back to kind.yaml's node image, pulling the images, when the registry does not serve it.

const kindNodeDir = "infra/tests/kind/operator-apply"

// kindNodeCopy copies node-image.sh, kind.yaml and images.lock into a directory of their own, so a
// test can change them.
func kindNodeCopy(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"node-image.sh", "kind.yaml", "images.lock"} {
		data := readRepoFile(t, kindNodeDir, name)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runNodeImage(t *testing.T, script string, env []string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func nodeImageRef(t *testing.T, dir string) string {
	t.Helper()
	out, stderr, err := runNodeImage(t, filepath.Join(dir, "node-image.sh"), []string{"GITHUB_REPOSITORY_OWNER=GetLoopScale"}, "ref")
	if err != nil {
		t.Fatalf("node-image.sh ref: %v\n%s", err, stderr)
	}
	return out
}

func editFile(t *testing.T, path, old, replacement string) {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // inside the test's directory
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%s does not contain %q", path, old)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), old, replacement, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestKindNodeImageTagNamesTheBaseTheLockAndTheBuild(t *testing.T) {
	ref := nodeImageRef(t, kindNodeCopy(t))
	if !strings.HasPrefix(ref, "ghcr.io/getloopscale/loopruntime-kind-node:v1.34.11-") {
		t.Fatalf("ref = %q, want ghcr.io/getloopscale/loopruntime-kind-node:v1.34.11-<hash>", ref)
	}
	if again := nodeImageRef(t, kindNodeCopy(t)); again != ref {
		t.Fatalf("the same inputs named two images: %q and %q", ref, again)
	}

	digest := "sha256:797e6681925f16de9db1661c1aa59404ee47588e0a0a2ab2223a5747bc81a287"
	changes := []struct {
		name, file, old, replacement string
	}{
		{"a pinned image's digest", "images.lock", digest, "sha256:" + strings.Repeat("0", 64)},
		{"a pinned image's tag", "images.lock", "v1.21.4\t" + digest, "v1.21.5\t" + digest},
		{"the base node image", "kind.yaml", "@sha256:44e222ee", "@sha256:00e222ee"},
		{"the build", "node-image.sh", "--platform linux/amd64", "--platform linux/arm64"},
	}
	for _, c := range changes {
		t.Run(c.name, func(t *testing.T) {
			dir := kindNodeCopy(t)
			editFile(t, filepath.Join(dir, c.file), c.old, c.replacement)
			if changed := nodeImageRef(t, dir); changed == ref {
				t.Errorf("changing %s kept the tag %q", c.name, ref)
			}
		})
	}

	t.Run("a comment of the lock", func(t *testing.T) {
		dir := kindNodeCopy(t)
		editFile(t, filepath.Join(dir, "images.lock"), "# repository\ttag\tdigest", "# repository\ttag\tdigest, by hand")
		if changed := nodeImageRef(t, dir); changed != ref {
			t.Errorf("a comment changed the tag from %q to %q", ref, changed)
		}
	})
}

// fakeTools writes stand-ins for docker, kind and sudo. docker pull succeeds when FAKE_PULL is
// "ok"; kind create records its arguments and stops install.sh there.
func fakeTools(t *testing.T) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	tools := map[string]string{
		"docker": `#!/bin/sh
echo "$*" >>"$FAKE_DIR/docker"
case "$1" in
  pull) [ "$FAKE_PULL" = ok ] ;;
  *) exit 0 ;;
esac
`,
		"kind": `#!/bin/sh
case "$1 $2" in
  "get clusters") exit 0 ;;
  "create cluster") echo "$*" >"$FAKE_DIR/kind-create"; exit 3 ;;
esac
exit 0
`,
		"sudo": "#!/bin/sh\nexit 0\n",
	}
	for name, body := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
			t.Fatal(err)
		}
	}
	return bin, dir
}

func TestKindNodeImageChoiceFallsBackWhenTheRegistryDoesNotServeIt(t *testing.T) {
	dir := kindNodeCopy(t)
	ref := nodeImageRef(t, dir)
	base := "kindest/node:v1.34.11@sha256:44e222ee2132dab25ff87301682f89eb82c7880ea3a1bf543bfe9708fd08d67d"
	for _, c := range []struct {
		pull, want, says string
	}{
		{"ok", ref, "holds every image"},
		{"denied", base, "does not serve"},
	} {
		t.Run(c.pull, func(t *testing.T) {
			bin, fakes := fakeTools(t)
			env := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "FAKE_DIR=" + fakes, "FAKE_PULL=" + c.pull, "GITHUB_REPOSITORY_OWNER=getloopscale"}
			out, stderr, err := runNodeImage(t, filepath.Join(dir, "node-image.sh"), env, "choose")
			if err != nil {
				t.Fatalf("node-image.sh choose: %v\n%s", err, stderr)
			}
			if out != c.want {
				t.Errorf("chose %q, want %q", out, c.want)
			}
			if !strings.Contains(stderr, c.says) {
				t.Errorf("stderr does not say %q: %s", c.says, stderr)
			}
		})
	}
}

func TestKindInstallBootsTheChosenNodeImage(t *testing.T) {
	ref := nodeImageRef(t, kindNodeCopy(t))
	base := "kindest/node:v1.34.11@sha256:44e222ee2132dab25ff87301682f89eb82c7880ea3a1bf543bfe9708fd08d67d"
	for _, c := range []struct{ pull, want string }{{"ok", ref}, {"denied", base}} {
		t.Run(c.pull, func(t *testing.T) {
			bin, fakes := fakeTools(t)
			cmd := exec.Command("bash", filepath.Join(repoRoot(), kindNodeDir, "install.sh"), "node-image-test")
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_DIR="+fakes, "FAKE_PULL="+c.pull, "GITHUB_REPOSITORY_OWNER=getloopscale")
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("install.sh went past the stand-in kind create:\n%s", out)
			}
			args, readErr := os.ReadFile(filepath.Join(fakes, "kind-create")) //nolint:gosec // inside the test's directory
			if readErr != nil {
				t.Fatalf("install.sh did not create the cluster: %v\n%s", readErr, out)
			}
			if !strings.Contains(" "+strings.TrimSpace(string(args))+" ", " --image "+c.want+" ") {
				t.Errorf("kind create cluster %s, want --image %s", strings.TrimSpace(string(args)), c.want)
			}
		})
	}
}
