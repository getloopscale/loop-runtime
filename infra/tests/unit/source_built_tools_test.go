// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// A tool of infra/tools/source-builds.lock is built by tool-builds.yml because every upstream
// release of it carries a vulnerability its Go fixes (#1744). A lock that still pins the
// upstream binary of such a tool ships the vulnerable build: the heavy-job image's CVE gate
// refused promtool, task and helmfile for exactly that (#1814).

type lockLine struct {
	file, name, version, platform, url, unpack string
}

func readLock(t *testing.T, rel string) []lockLine {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), rel))
	if err != nil {
		t.Fatal(err)
	}
	var lines []lockLine
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 6 {
			t.Fatalf("%s: %q has %d fields, want 6", rel, line, len(f))
		}
		lines = append(lines, lockLine{rel, f[0], f[1], f[2], f[4], f[5]})
	}
	return lines
}

func sourceBuilds(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "tools", "source-builds.lock"))
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		versions[f[0]] = f[1]
	}
	if len(versions) == 0 {
		t.Fatal("source-builds.lock names no tool: this test checks nothing")
	}
	return versions
}

// heldUpstream are source-built tools a lock keeps at the upstream binary on purpose, each with
// the issue that ends the hold. promtool must evaluate rules like the Prometheus servers, which
// run 2.x, and the 3.x build gives a rule test another answer.
var heldUpstream = map[string]string{
	"promtool": "#1852",
}

func TestEveryLockPinsTheSourceBuildOfASourceBuiltTool(t *testing.T) {
	builds := sourceBuilds(t)
	pinned := map[string]bool{}
	for _, rel := range []string{"infra/tools/tools.lock", "infra/tools/test-tools.lock"} {
		for _, l := range readLock(t, rel) {
			version, built := builds[l.name]
			if !built {
				continue
			}
			pinned[l.name] = true
			want := "oci://ghcr.io/getloopscale/loopruntime-tools-" + l.name + "@sha256:"
			if issue, held := heldUpstream[l.name]; held {
				if strings.HasPrefix(l.url, want) {
					t.Errorf("%s pins the source build of %s, held at upstream by %s: drop the hold", rel, l.name, issue)
				}
				continue
			}
			if !strings.HasPrefix(l.url, want) || l.version != version || l.unpack != "oci:"+l.name {
				t.Errorf("%s pins %s %s for %s from %s: source-builds.lock builds %s, so the lock takes %s<digest> at that version",
					rel, l.name, l.version, l.platform, l.url, version, want)
			}
		}
	}
	for name := range builds {
		if !pinned[name] {
			t.Errorf("no lock pins %s, which source-builds.lock builds: drop its line there, or pin the build", name)
		}
	}
}

// install-tools.sh needs cosign and oras to install an OCI artifact, from the lock it is given
// or PATH. A step that hands it a lock cut down by grep must keep them in the cut.
func TestEveryInstallOfASourceBuiltToolBringsCosignAndOras(t *testing.T) {
	builds := sourceBuilds(t)
	files := []string{"infra/images/heavy-job/Dockerfile", ".github/actions/test-prerequisites/action.yml"}
	workflows, err := filepath.Glob(filepath.Join(repoRoot(), ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range workflows {
		files = append(files, strings.TrimPrefix(w, repoRoot()+string(filepath.Separator)))
	}
	filter := regexp.MustCompile(`grep -P '\^\(?([a-z0-9|-]+)\)?\\t' "?[^ ]*?(tools|test-tools)\.lock`)
	// A whole test-tools.lock, given to install-tools.sh as is, has no cosign or oras.
	ociTools := regexp.MustCompile(`grep -P '\^\((cosign\|oras|oras\|cosign)\)\\t'`)
	call := regexp.MustCompile(`bash "?\S*install-tools\.sh`)
	whole := regexp.MustCompile(`install-tools\.sh "?[^ ]*test-tools\.lock`)
	testToolsBuilt := false
	for _, l := range readLock(t, "infra/tools/test-tools.lock") {
		if _, held := heldUpstream[l.name]; held {
			continue
		}
		if _, ok := builds[l.name]; ok {
			testToolsBuilt = true
		}
	}
	checked := 0
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(repoRoot(), rel))
		if err != nil {
			t.Fatal(err)
		}
		// A step is the text from one install-tools.sh call to the next: every grep in it feeds
		// the call that ends it.
		// cosign and oras installed by an earlier step of the file (onto PATH) serve the later ones.
		early := ociTools.FindIndex(data)
		if testToolsBuilt {
			if at := whole.FindIndex(data); at != nil && (early == nil || early[0] > at[0]) {
				t.Errorf("%s installs the whole test-tools.lock, which pins a source-built tool but not cosign and oras", rel)
			}
		}
		text := string(data)
		var steps []string
		from := 0
		for _, at := range call.FindAllStringIndex(text, -1) {
			steps = append(steps, text[from:at[1]])
			from = at[1]
		}
		for _, step := range steps {
			names := map[string]bool{}
			for _, m := range filter.FindAllStringSubmatch(step, -1) {
				for _, n := range strings.Split(m[1], "|") {
					names[n] = true
				}
			}
			var built []string
			for n := range names {
				if _, held := heldUpstream[n]; held {
					continue
				}
				if _, ok := builds[n]; ok {
					built = append(built, n)
				}
			}
			if len(built) == 0 {
				continue
			}
			sort.Strings(built)
			checked++
			if (!names["cosign"] || !names["oras"]) && (early == nil || early[0] > strings.Index(text, step)) {
				t.Errorf("%s installs %s, built from source and pinned as an OCI artifact, from a lock cut without cosign and oras",
					rel, strings.Join(built, ", "))
			}
		}
	}
	if checked == 0 {
		t.Fatal("no step installs a source-built tool from a cut lock: this test checks nothing")
	}
}
