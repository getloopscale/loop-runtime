// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package testimages

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var (
	pinnedByDigest = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	// digestRef finds an image reference pinned by digest inside a step's script.
	digestRef = regexp.MustCompile(`[A-Za-z0-9._:/-]+@sha256:[0-9a-f]{64}`)
)

// fromDockerHub reports whether a reference resolves to Docker Hub: no registry host in the
// first path segment, or one of Docker Hub's own names.
func fromDockerHub(ref string) bool {
	first, _, found := strings.Cut(ref, "/")
	if !found || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		return true
	}
	switch first {
	case "docker.io", "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		return true
	}
	return false
}

func checkImage(t *testing.T, where, ref string) {
	t.Helper()
	if fromDockerHub(ref) {
		t.Errorf("%s: %q comes from Docker Hub, which rate limits anonymous pulls on shared CI runners; use mirror.gcr.io or another registry", where, ref)
	}
	if !pinnedByDigest.MatchString(ref) {
		t.Errorf("%s: %q is not pinned by digest (@sha256:...)", where, ref)
	}
}

func TestDockerTestImagesComeFromAMirrorPinnedByDigest(t *testing.T) {
	for _, ref := range All {
		checkImage(t, "testimages", ref)
	}
}

func TestDockerHubReferencesAreRecognised(t *testing.T) {
	for ref, want := range map[string]bool{
		"postgres:16":                       true,
		"grafana/promtail:3.0.0":            true,
		"docker.io/grafana/promtail:3.0.0":  true,
		"registry-1.docker.io/library/x:1":  true,
		"mirror.gcr.io/library/postgres:16": false,
		"quay.io/openbao/openbao:2.5.4":     false,
		"localhost/x:1":                     false,
		"k3d-registry:5000/x:1":             false,
	} {
		if got := fromDockerHub(ref); got != want {
			t.Errorf("fromDockerHub(%q) = %v, want %v", ref, got, want)
		}
	}
}

// The service and job containers of the workflows are pulled by the runner before any step
// runs, so no step can route them elsewhere: the reference itself has to. The same holds for
// `uses: docker://` and for the images a step's script names by digest.
func TestWorkflowContainerImagesComeFromAMirrorPinnedByDigest(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "..", ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflow found under .github/workflows: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var wf struct {
			Jobs map[string]struct {
				Container any `yaml:"container"`
				Services  map[string]struct {
					Image string `yaml:"image"`
				} `yaml:"services"`
				Steps []struct {
					Uses string `yaml:"uses"`
					Run  string `yaml:"run"`
				} `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal(data, &wf); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		name := filepath.Base(file)
		for job, j := range wf.Jobs {
			for service, s := range j.Services {
				checkImage(t, name+" jobs."+job+".services."+service, s.Image)
			}
			for i, step := range j.Steps {
				where := fmt.Sprintf("%s jobs.%s.steps[%d]", name, job, i)
				if ref, ok := strings.CutPrefix(step.Uses, "docker://"); ok {
					checkImage(t, where+".uses", ref)
				}
				// A script may pull any image; the ones it pins are checked for their registry.
				for _, ref := range digestRef.FindAllString(step.Run, -1) {
					if fromDockerHub(ref) {
						t.Errorf("%s.run: %q comes from Docker Hub, which rate limits anonymous pulls on shared CI runners; use mirror.gcr.io or another registry", where, ref)
					}
				}
			}
			switch c := j.Container.(type) {
			case string:
				checkImage(t, name+" jobs."+job+".container", c)
			case map[string]any:
				if image, ok := c["image"].(string); ok {
					checkImage(t, name+" jobs."+job+".container.image", image)
				}
			}
		}
	}
}

// Tests in other modules, such as api/tests/integration, cannot import this package; their
// image constants (a name ending in Image) are held to the same rule.
func TestImageConstantsOfEveryTestComeFromAMirrorPinnedByDigest(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	found := 0
	for _, path := range trackedTestFiles(t, root) {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, name := range spec.Names {
				if !strings.HasSuffix(strings.ToLower(name.Name), "image") || i >= len(spec.Values) {
					continue
				}
				lit, ok := spec.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				ref, err := strconv.Unquote(lit.Value)
				if err != nil || !strings.ContainsAny(ref, ":@") {
					continue
				}
				found++
				rel, _ := filepath.Rel(root, path)
				checkImage(t, rel+" "+name.Name, ref)
			}
			return true
		})
	}
	if found == 0 {
		t.Fatal("found no image constant in any test: the walk does not reach the tests")
	}
}

// trackedTestFiles lists the Go test files git tracks under root. It reads the index rather
// than the working tree, so a directory another test creates or removes while this runs
// never enters the list.
func trackedTestFiles(t *testing.T, root string) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--", "*_test.go").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("git ls-files in %s: %v\n%s", root, err, exitErr.Stderr)
		}
		t.Fatalf("git ls-files in %s: %v", root, err)
	}
	var paths []string
	for _, rel := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if rel == "" {
			continue
		}
		paths = append(paths, filepath.Join(root, filepath.FromSlash(rel)))
	}
	return paths
}

// Other test packages run in the same job and create and remove directories inside the
// working tree (helm writes charts/<chart>/tmpcharts-<pid> while helmfile renders). Only the
// files git tracks can be listed without racing them.
func TestTrackedTestFilesIgnoresWhatOtherTestsCreate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git is not on PATH: %v", err)
	}
	root := t.TempDir()
	write := func(rel string) {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("package x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write("pkg/tracked_test.go")
	write("pkg/helper.go")
	git("init", "-q")
	git("add", "pkg")
	write("charts/api/tmpcharts-4242/created_by_another_test_test.go")

	got := trackedTestFiles(t, root)
	want := []string{filepath.Join(root, "pkg", "tracked_test.go")}
	if !slices.Equal(got, want) {
		t.Fatalf("trackedTestFiles(%s) = %v, want %v", root, got, want)
	}
}
