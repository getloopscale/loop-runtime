// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Regression-lock: the model checks in formal/ run a TLC that sits in the
// repository, never one downloaded at run time.
//
// formal/delivery/check.sh and formal/sources/check.sh downloaded tla2tools.jar
// from the tlaplus v1.8.0 release and checked its SHA-256. That release is not
// immutable: on 2026-12-24 at 01:04 UTC tlaplus replaced the asset with another
// build, the hash check refused it, and every TLC job of CI went red on develop.
// The hash did its job; the source was the fault. The jar now lives in
// formal/tools, and these tests keep it that way.
package repoinvariants

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

// fetchPattern matches what a script needs to reach the network: a URL or a
// download command.
var fetchPattern = regexp.MustCompile(`https?://|\b(curl|wget)\b`)

// pinnedHashPattern matches the TLA_SHA256 a check script verifies the jar with.
var pinnedHashPattern = regexp.MustCompile(`^TLA_SHA256=([0-9a-f]{64})$`)

// formalScripts lists the shell scripts under formal/ of the checkout.
func formalScripts(t *testing.T) (root string, scripts []string) {
	t.Helper()
	root = qtestutil.MustRepoRoot()
	err := filepath.WalkDir(filepath.Join(root, "formal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".sh") {
			scripts = append(scripts, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking formal/: %v", err)
	}
	// A guard that scanned nothing has verified nothing.
	for _, want := range []string{"formal/delivery/check.sh", "formal/sources/check.sh"} {
		found := false
		for _, s := range scripts {
			if strings.HasSuffix(filepath.ToSlash(s), want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s is missing from the scan of formal/; update this test with the new layout", want)
		}
	}
	return root, scripts
}

// codeLines returns the lines of a shell script that are not comments.
func codeLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return lines
}

func TestFormalScriptsDoNotDownload(t *testing.T) {
	root, scripts := formalScripts(t)
	for _, script := range scripts {
		rel, _ := filepath.Rel(root, script)
		for _, line := range codeLines(t, script) {
			if fetchPattern.MatchString(line) {
				t.Errorf("%s reaches the network: %q\n"+
					"    A release asset of a third party can be replaced under the same URL, as the\n"+
					"    tlaplus v1.8.0 jar was on 2026-12-24. Keep the tool in formal/tools with its\n"+
					"    SHA-256 and its origin in formal/tools/NOTICE, or, when it is too large for\n"+
					"    the repository, copy it out of an image named by digest.", rel, line)
			}
		}
	}
}

// TestFormalTLCJarMatchesEveryPinnedHash holds each script that runs TLC to
// one TLA_SHA256 equal to the hash of formal/tools/tla2tools.jar, and to a
// sha256sum --check of the jar before it runs.
func TestFormalTLCJarMatchesEveryPinnedHash(t *testing.T) {
	root, scripts := formalScripts(t)
	body, err := os.ReadFile(filepath.Join(root, "formal", "tools", "tla2tools.jar"))
	if err != nil {
		t.Fatalf("the TLC jar the model checks run: %v", err)
	}
	sum := sha256.Sum256(body)
	actual := hex.EncodeToString(sum[:])

	runners := 0
	for _, script := range scripts {
		rel, _ := filepath.Rel(root, script)
		lines := codeLines(t, script)
		if !anyContains(lines, "tla2tools.jar") {
			continue
		}
		runners++
		var pins []string
		for _, line := range lines {
			if strings.Contains(line, "TLA_SHA256=") {
				m := pinnedHashPattern.FindStringSubmatch(line)
				if m == nil {
					t.Errorf("%s assigns TLA_SHA256 in a form this test cannot read: %q; write TLA_SHA256=<64 hex digits>", rel, line)
					continue
				}
				pins = append(pins, m[1])
			}
		}
		if len(pins) != 1 {
			t.Errorf("%s runs TLC with %d TLA_SHA256 pins, want exactly one", rel, len(pins))
		}
		for _, pin := range pins {
			if pin != actual {
				t.Errorf("%s pins TLA_SHA256=%s, but formal/tools/tla2tools.jar has %s;\n"+
					"    the jar, formal/tools/NOTICE and every TLA_SHA256 change together.", rel, pin, actual)
			}
		}
		if !anyContains(lines, "sha256sum --check") {
			t.Errorf("%s runs TLC without a sha256sum --check of the jar", rel)
		}
	}
	if runners < 2 {
		t.Errorf("found %d scripts under formal/ that run tla2tools.jar, want both check.sh scripts", runners)
	}
}

func anyContains(lines []string, s string) bool {
	for _, line := range lines {
		if strings.Contains(line, s) {
			return true
		}
	}
	return false
}

// A tool too large for the repository, as Apalache is (192 MB), runs from a
// container image named by its digest. A digest names the bytes, so the source
// cannot change under it the way a release asset or an image tag can.
var (
	imageAssignPattern = regexp.MustCompile(`^([A-Z][A-Z0-9_]*_IMAGE)=(.*)$`)
	digestImagePattern = regexp.MustCompile(`^[a-z0-9.-]+(/[a-z0-9._-]+)+@sha256:[0-9a-f]{64}$`)
	dockerUsePattern   = regexp.MustCompile(`\bdocker\s+(pull|create|run)\b`)
)

// unpinnedImageUses returns, for the code lines of one script, each image
// assignment that is not a digest and each docker pull, create or run that
// names neither a digest nor a variable assigned one.
func unpinnedImageUses(lines []string) []string {
	pinned := map[string]bool{}
	var bad []string
	for _, line := range lines {
		m := imageAssignPattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if digestImagePattern.MatchString(m[2]) {
			pinned[m[1]] = true
		} else {
			bad = append(bad, line)
		}
	}
	for _, line := range lines {
		if !dockerUsePattern.MatchString(line) || strings.Contains(line, "@sha256:") {
			continue
		}
		named := false
		for name := range pinned {
			if strings.Contains(line, "$"+name) || strings.Contains(line, "${"+name+"}") {
				named = true
			}
		}
		if !named {
			bad = append(bad, line)
		}
	}
	return bad
}

func TestUnpinnedImageUses(t *testing.T) {
	const digest = "@sha256:9ae9b33e01a36c610f2caabc48c10794ad295b0feedebf60dc9f366e1c573199"
	cases := []struct {
		name  string
		lines []string
		bad   int
	}{
		{"digest variable", []string{"TOOL_IMAGE=ghcr.io/org/tool" + digest, `docker create "$TOOL_IMAGE"`}, 0},
		{"digest variable in braces", []string{"TOOL_IMAGE=ghcr.io/org/tool" + digest, `docker run --rm "${TOOL_IMAGE}"`}, 0},
		{"literal digest", []string{"docker pull ghcr.io/org/tool" + digest}, 0},
		{"tag variable", []string{"TOOL_IMAGE=ghcr.io/org/tool:v1", `docker create "$TOOL_IMAGE"`}, 2},
		{"literal tag", []string{"docker run ghcr.io/org/tool:v1"}, 1},
		{"variable never assigned", []string{`docker create "$OTHER_IMAGE"`}, 1},
		{"no image", []string{"java -jar tla2tools.jar"}, 0},
	}
	for _, tc := range cases {
		if got := unpinnedImageUses(tc.lines); len(got) != tc.bad {
			t.Errorf("%s: %d unpinned uses %q, want %d", tc.name, len(got), got, tc.bad)
		}
	}
}

func TestFormalImagesArePinnedByDigest(t *testing.T) {
	root, scripts := formalScripts(t)
	for _, script := range scripts {
		rel, _ := filepath.Rel(root, script)
		for _, line := range unpinnedImageUses(codeLines(t, script)) {
			t.Errorf("%s uses an image without a digest: %q\n"+
				"    A tag can be moved to other bytes; name the image as <repository>@sha256:<digest>.", rel, line)
		}
	}
}
