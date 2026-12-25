// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Dependabot version updates reach every dependency manifest the repository keeps.
//
// The alerts on main had piled up to 296 because no version update was configured: the
// renovate.json the repository carried was never run by any bot. These tests hold
// .github/dependabot.yml to the tree in both directions. A new go.mod, lockfile, Dockerfile
// or composite action fails here until its directory is listed, and a listed directory that
// no longer holds a manifest of its ecosystem fails too, so a deleted directory leaves no
// stale entry behind.

package unit

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const dependabotConfig = ".github/dependabot.yml"

// dependabotExclusions are the directories that hold a manifest Dependabot must not update,
// keyed by ecosystem, each with its reason.
var dependabotExclusions = map[string]map[string]string{
	"docker": {
		"/infra/tests/e2e/fixtures/broken-build":              "the build fails on purpose",
		"/infra/tests/e2e/fixtures/malicious-dockerfile":      "the Dockerfile is hostile on purpose",
		"/infra/tests/livetest/dogfood/fixtures/broken-build": "the build fails on purpose",
	},
}

type dependabotFile struct {
	Version int `yaml:"version"`
	Updates []struct {
		Ecosystem    string   `yaml:"package-ecosystem"`
		Directory    string   `yaml:"directory"`
		Directories  []string `yaml:"directories"`
		TargetBranch string   `yaml:"target-branch"`
	} `yaml:"updates"`
}

// loadDependabot returns, per ecosystem, the directories the config lists with every glob
// expanded against the tree, plus the raw config.
func loadDependabot(t *testing.T, root string) (map[string][]string, dependabotFile) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, dependabotConfig))
	if err != nil {
		t.Fatalf("read %s: %v", dependabotConfig, err)
	}
	var cfg dependabotFile
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse %s: %v", dependabotConfig, err)
	}
	listed := map[string][]string{}
	for _, u := range cfg.Updates {
		dirs := u.Directories
		if u.Directory != "" {
			dirs = append(dirs, u.Directory)
		}
		for _, d := range dirs {
			if !strings.Contains(d, "*") {
				listed[u.Ecosystem] = append(listed[u.Ecosystem], d)
				continue
			}
			matches, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(d)))
			if err != nil {
				t.Fatalf("%s: bad glob %q: %v", dependabotConfig, d, err)
			}
			if len(matches) == 0 {
				t.Errorf("%s: %s glob %q matches no directory", dependabotConfig, u.Ecosystem, d)
			}
			for _, m := range matches {
				rel, _ := filepath.Rel(root, m)
				listed[u.Ecosystem] = append(listed[u.Ecosystem], "/"+filepath.ToSlash(rel))
			}
		}
	}
	return listed, cfg
}

// lockfileDeclaresPackages reports whether an npm lockfile names any package besides its root.
func lockfileDeclaresPackages(t *testing.T, path string) bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var lock struct {
		Packages map[string]json.RawMessage `json:"packages"`
	}
	if err := json.Unmarshal(raw, &lock); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for k := range lock.Packages {
		if k != "" {
			return true
		}
	}
	return false
}

func isDockerfile(name string) bool {
	return name == "Dockerfile" || strings.HasPrefix(name, "Dockerfile.")
}

// manifestDirs walks the tree and returns, per ecosystem, every directory holding a manifest
// Dependabot reads.
func manifestDirs(t *testing.T, root string) map[string][]string {
	t.Helper()
	found := map[string]map[string]bool{}
	add := func(eco, dir string) {
		if found[eco] == nil {
			found[eco] = map[string]bool{}
		}
		found[eco][dir] = true
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		dir := "/" + filepath.ToSlash(rel)
		if rel == "." {
			dir = "/"
		}
		switch name := d.Name(); {
		case name == "go.mod":
			add("gomod", dir)
		case name == "package-lock.json":
			if lockfileDeclaresPackages(t, path) {
				add("npm", dir)
			}
		case isDockerfile(name):
			add("docker", dir)
		case name == "action.yml" && strings.HasPrefix(dir, "/.github/actions/"):
			add("github-actions", dir)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if entries, err := os.ReadDir(filepath.Join(root, ".github", "workflows")); err == nil && len(entries) > 0 {
		add("github-actions", "/")
	}
	out := map[string][]string{}
	for eco, dirs := range found {
		for d := range dirs {
			out[eco] = append(out[eco], d)
		}
		slices.Sort(out[eco])
	}
	return out
}

func TestDependabotCoversEveryManifest(t *testing.T) {
	root := repoRoot()
	listed, _ := loadDependabot(t, root)
	for eco, dirs := range manifestDirs(t, root) {
		for _, d := range dirs {
			if _, excluded := dependabotExclusions[eco][d]; excluded {
				continue
			}
			if !slices.Contains(listed[eco], d) {
				t.Errorf("%s holds a %s manifest that %s does not list; add the directory, or an exclusion with its reason here", d, eco, dependabotConfig)
			}
		}
	}
}

func TestDependabotListsOnlyDirectoriesWithAManifest(t *testing.T) {
	root := repoRoot()
	listed, _ := loadDependabot(t, root)
	present := manifestDirs(t, root)
	for eco, dirs := range listed {
		for _, d := range dirs {
			if !slices.Contains(present[eco], d) {
				t.Errorf("%s lists %s for %s, which holds no %s manifest there", dependabotConfig, d, eco, eco)
			}
			if _, excluded := dependabotExclusions[eco][d]; excluded {
				t.Errorf("%s lists %s for %s, which this test excludes", dependabotConfig, d, eco)
			}
		}
	}
}

// Work lands on develop and main only receives releases, so an update opened against main
// would skip the integration branch.
func TestDependabotTargetsDevelop(t *testing.T) {
	_, cfg := loadDependabot(t, repoRoot())
	if cfg.Version != 2 {
		t.Errorf("%s: version %d, want 2", dependabotConfig, cfg.Version)
	}
	if len(cfg.Updates) == 0 {
		t.Fatalf("%s declares no updates", dependabotConfig)
	}
	for _, u := range cfg.Updates {
		if u.TargetBranch != "develop" {
			t.Errorf("%s: %s updates target %q, want develop", dependabotConfig, u.Ecosystem, u.TargetBranch)
		}
	}
}
