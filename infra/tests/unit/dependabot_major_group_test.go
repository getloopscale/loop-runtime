// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// A major update changes behaviour on purpose and needs its own review. With one group per
// ecosystem, a weekly github-actions pull request carried setup-go 5 to 7, upload-artifact
// 4 to 7, download-artifact 4 to 8 and paths-filter 3 to 4 among patch bumps, and setup-go
// v6's GOTOOLCHAIN=local broke the merge queue. Dependabot puts a dependency in the first
// group it matches, so each ecosystem lists a major-only group first and the rest after it.

package unit

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestEveryDependabotEcosystemOpensMajorUpdatesInTheirOwnPullRequest(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "dependabot.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Updates []struct {
			Ecosystem string    `yaml:"package-ecosystem"`
			Groups    yaml.Node `yaml:"groups"`
		} `yaml:"updates"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		t.Fatalf("dependabot.yml: %v", err)
	}
	if len(file.Updates) == 0 {
		t.Fatal("dependabot.yml lists no update")
	}
	for _, update := range file.Updates {
		groups := update.Groups.Content // name, value, name, value, in file order
		if len(groups) < 4 {
			t.Errorf("%s: want a major-only group first and a group for the rest, got %d group(s)", update.Ecosystem, len(groups)/2)
			continue
		}
		for i := 0; i < len(groups); i += 2 {
			var group struct {
				UpdateTypes []string `yaml:"update-types"`
			}
			if err := groups[i+1].Decode(&group); err != nil {
				t.Fatalf("%s group %s: %v", update.Ecosystem, groups[i].Value, err)
			}
			first := i == 0
			if first && (len(group.UpdateTypes) != 1 || group.UpdateTypes[0] != "major") {
				t.Errorf("%s: the first group, %s, must take major updates only (update-types: [major]), got %v",
					update.Ecosystem, groups[i].Value, group.UpdateTypes)
			}
			if !first {
				for _, kind := range group.UpdateTypes {
					if kind == "major" {
						t.Errorf("%s: group %s also takes major updates", update.Ecosystem, groups[i].Value)
					}
				}
			}
		}
	}
}
