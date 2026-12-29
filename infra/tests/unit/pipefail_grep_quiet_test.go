// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Under pipefail, `producer | grep -q pattern` fails when grep stops at its first match while
// the producer still has something to write: the producer's next write gets SIGPIPE and the
// pipeline returns 141. A check that matched then reads as failed, or, behind `!` or `&&`,
// lets through what it was there to refuse. bash's own echo and printf write one line at a
// time, so whether it happens depends on how the machine schedules the two processes. The
// shell code here captures the output first and searches the captured text instead:
// `grep -q pattern <<<"$out"`, or `[[ ... ]]` for a single value.

// pipeIntoEarlyGrep finds a pipe (not `||`) into a grep whose options make it stop reading
// before its input ends: -q, -m and their long forms.
var pipeIntoEarlyGrep = regexp.MustCompile(`(?:^|[^|])\|\s*grep((?:\s+-[^\s|;&)]+)*)`)

// runsWithoutPipefail holds the lines the walk below finds in a pipefail script that some
// other shell runs, each with that shell.
var runsWithoutPipefail = map[string]string{
	`infra/preprod/network-check.sh: "wget -S -T 10 -O- http://$LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME/api/v1/write 2>&1 | grep -q ' 405 '"`: "the probe runs it in the pod's sh -c",
}

var setsPipefail = regexp.MustCompile(`(?m)^[^#\n]*\bset\b[^#\n]*\bpipefail\b`)

func stopsEarly(options string) bool {
	for _, option := range strings.Fields(options) {
		switch {
		case option == "--quiet", option == "--silent", strings.HasPrefix(option, "--max-count"):
			return true
		case strings.HasPrefix(option, "--"):
		case strings.ContainsAny(strings.TrimLeft(option, "-"), "qm"):
			return true
		}
	}
	return false
}

// earlyGrepLines returns the lines of a shell script that pipe into a grep that stops early.
func earlyGrepLines(script string) []string {
	var found []string
	for _, line := range strings.Split(script, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		for _, m := range pipeIntoEarlyGrep.FindAllStringSubmatch(line, -1) {
			if stopsEarly(m[1]) {
				found = append(found, strings.TrimSpace(line))
				break
			}
		}
	}
	return found
}

// yamlShellUnderPipefail returns every string of a YAML document that bash runs with
// pipefail: one that sets it itself, or a GitHub Actions `run` whose shell is bash, which
// GitHub starts as `bash -eo pipefail`.
func yamlShellUnderPipefail(node *yaml.Node, shell string, found *[]string) {
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			yamlShellUnderPipefail(child, shell, found)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i].Value, node.Content[i+1]
			switch {
			case key == "shell" && value.Kind == yaml.ScalarNode:
				shell = value.Value
			case key == "defaults" && value.Kind == yaml.MappingNode:
				for j := 0; j+1 < len(value.Content); j += 2 {
					if run := value.Content[j+1]; value.Content[j].Value == "run" && run.Kind == yaml.MappingNode {
						for k := 0; k+1 < len(run.Content); k += 2 {
							if run.Content[k].Value == "shell" {
								shell = run.Content[k+1].Value
							}
						}
					}
				}
			}
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i].Value, node.Content[i+1]
			if key == "run" && value.Kind == yaml.ScalarNode && shell == "bash" {
				*found = append(*found, value.Value)
				continue
			}
			yamlShellUnderPipefail(value, shell, found)
		}
	case yaml.ScalarNode:
		if setsPipefail.MatchString(node.Value) {
			*found = append(*found, node.Value)
		}
	}
}

func TestShellUnderPipefailNeverPipesIntoAGrepThatStopsEarly(t *testing.T) {
	root := repoRoot()
	skip := map[string]bool{".git": true, "vendor": true, "node_modules": true, ".terraform": true, "target": true}
	var offenders []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		var scripts []string
		switch filepath.Ext(path) {
		case ".sh", ".bash":
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if setsPipefail.Match(raw) {
				scripts = []string{string(raw)}
			}
		case ".yml", ".yaml":
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !setsPipefail.Match(raw) && !strings.Contains(string(raw), "shell: bash") {
				return nil
			}
			var doc yaml.Node
			if yaml.Unmarshal(raw, &doc) != nil {
				// A Helm template is not YAML until it is rendered: the whole file counts.
				scripts = []string{string(raw)}
				break
			}
			yamlShellUnderPipefail(&doc, "", &scripts)
		}
		for _, script := range scripts {
			for _, line := range earlyGrepLines(script) {
				if _, other := runsWithoutPipefail[rel+": "+line]; !other {
					offenders = append(offenders, rel+": "+line)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(offenders) > 0 {
		t.Errorf("%d pipes into a grep that stops reading early, in shell that runs with pipefail; capture the output and search it instead:\n  %s",
			len(offenders), strings.Join(offenders, "\n  "))
	}
}

func TestEarlyGrepLinesTellsAnEarlyGrepFromOneThatReadsEverything(t *testing.T) {
	for line, want := range map[string]bool{
		`find . | grep -qvE '\.yml$' && fail`:     true,
		`kind get clusters | grep -qx "$cluster"`: true,
		`helm list | grep --quiet chaos`:          true,
		`out | grep -m1 x`:                        true,
		`out | grep -c x >/dev/null`:              false,
		`grep -q x <<<"$out"`:                     false,
		`test -s f || grep -q x f`:                false,
		`# a comment: out | grep -q x`:            false,
		`out | grep -A6 "port: 3000" | grep -q y`: true,
		`out | grep -E 'quiet' | wc -l`:           false,
	} {
		if got := len(earlyGrepLines(line)) > 0; got != want {
			t.Errorf("earlyGrepLines(%q) found %v, want %v", line, got, want)
		}
	}
}
