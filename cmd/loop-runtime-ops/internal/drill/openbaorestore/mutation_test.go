// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package openbaorestore

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The negative controls of the scratch server's download and of the copy check (#1691). Each mutant breaks one guard through a
// go test -overlay, so no file changes, and runs the tests that name the guard: each of
// them must fail. A mutant they all survive means the guard is not exercised. This is the
// method of operators/internal/mutationtest, which this module cannot import.

type mutantEdit struct{ file, from, to string }

var copyCheckMutants = []struct {
	name     string
	edit     mutantEdit
	caughtBy []string
}{
	{"a copy of another size is restored",
		mutantEdit{"drill.go", "if check.Bytes != snap.Size || !check.SumsMatch {", "if false || !check.SumsMatch {"},
		[]string{"TestRunRefusesACopyOfAnotherSizeEvenWhenItsSumsMatch"}},
	{"a copy whose sums do not match is restored",
		mutantEdit{"drill.go", "if check.Bytes != snap.Size || !check.SumsMatch {", "if check.Bytes != snap.Size || false {"},
		[]string{"TestRunRefusesACopyWhoseSumsDoNotMatch"}},
	{"a copy that could not be checked is restored",
		mutantEdit{"drill.go", "\tif err != nil {\n\t\treturn report, fmt.Errorf(\"check the copy of", "\tif false {\n\t\treturn report, fmt.Errorf(\"check the copy of"},
		[]string{"TestRunStopsWhenTheCopyCannotBeChecked"}},
	{"the report leaves out the copied bytes",
		mutantEdit{"drill.go", "report.CopiedBytes = check.Bytes", "_ = check.Bytes"},
		[]string{"TestRunRestoresTheMarkerWrittenBeforeTheSnapshot", "TestRunRefusesACopyShorterThanTheSnapshot"}},
	{"the error leaves out why the sums failed",
		mutantEdit{"drill.go", `sums = "do not match: " + check.Detail`, `sums = "do not match"`},
		[]string{"TestRunRefusesACopyShorterThanTheSnapshot"}},
	{"the scratch server runs as the vault's own ServiceAccount",
		mutantEdit{"drill.go", "serviceAccountName: ` + DrillServiceAccount + `", "serviceAccountName: openbao"},
		[]string{"TestScratchServerDownloadsTheSnapshotAsItsOwnServiceAccount"}},
	{"the scratch server downloads another key",
		mutantEdit{"drill.go", "\"s3://` + src.Bucket + `/` + key + `\"", "\"s3://` + src.Bucket + `/latest.snap\""},
		[]string{"TestScratchServerDownloadsTheSnapshotAsItsOwnServiceAccount"}},
	{"a key that is not a plain object name reaches the manifest",
		mutantEdit{"drill.go", "if !plainKey.MatchString(snap.Key) {", "if false {"},
		[]string{"TestRunRefusesASnapshotKeyThatIsNotAPlainObjectName"}},
	{"a key with a line break passes the pattern",
		mutantEdit{"drill.go", "[A-Za-z0-9._-]*)*$`)", "[A-Za-z0-9._-]*)*`)"},
		[]string{"TestRunRefusesASnapshotKeyThatIsNotAPlainObjectName"}},
	{"a source that could not be read is used",
		mutantEdit{"drill.go", "\tif err != nil {\n\t\treturn report, fmt.Errorf(\"find where the scratch server downloads", "\tif false {\n\t\treturn report, fmt.Errorf(\"find where the scratch server downloads"},
		[]string{"TestRunStopsWhenTheSourceCannotBeRead"}},
	{"an upload container without an image is a source",
		mutantEdit{"kubectl.go", "if c.Image == \"\" {", "if false {"},
		[]string{"TestSourceOfCronJobReadsTheUploadDestinationAndItsImage"}},
	{"the script does not check the sums",
		mutantEdit{"kubectl.go", `(cd "$d" && sha256sum -c SHA256SUMS 2>&1)`, `true`},
		[]string{"TestCopyCheckScriptJudgesTheCopy"}},
	{"the script does not measure the file",
		mutantEdit{"kubectl.go", `"$(wc -c < "$f")"`, `"$(wc -c < "$f" | sed s/.$//)"`},
		[]string{"TestCopyCheckScriptJudgesTheCopy"}},
	{"an answer without a size or sums is taken",
		mutantEdit{"kubectl.go", "if !haveBytes || !haveSums {", "if (!haveBytes || !haveSums) && false {"},
		[]string{"TestParseCopyCheck"}},
	{"a size that is not a number is taken",
		mutantEdit{"kubectl.go", "\t\t\tif err != nil {\n\t\t\t\treturn CopyCheck{}, fmt.Errorf(\"the copy check printed", "\t\t\tif false {\n\t\t\t\treturn CopyCheck{}, fmt.Errorf(\"the copy check printed"},
		[]string{"TestParseCopyCheck"}},
	{"failed sums are read as matching",
		mutantEdit{"kubectl.go", "case line == \"sums=failed\":\n\t\t\thaveSums = true", "case line == \"sums=failed\":\n\t\t\tcheck.SumsMatch, haveSums = true, true"},
		[]string{"TestParseCopyCheck", "TestCopyCheckScriptJudgesTheCopy"}},
}

func TestMutationsAreCaught(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the mutation controls need the go command: %v", err)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range copyCheckMutants {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			src, err := os.ReadFile(filepath.Join(dir, m.edit.file)) //nolint:gosec // G304: a file of this package, named by its own mutant table
			if err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(string(src), m.edit.from); n != 1 {
				t.Fatalf("%s holds %d copies of the guard %q: update the mutant with the code", m.edit.file, n, m.edit.from)
			}
			tmp := t.TempDir()
			mutated := filepath.Join(tmp, m.edit.file)
			if err := os.WriteFile(mutated, []byte(strings.Replace(string(src), m.edit.from, m.edit.to, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{filepath.Join(dir, m.edit.file): mutated}})
			if err != nil {
				t.Fatal(err)
			}
			ov := filepath.Join(tmp, "overlay.json")
			if err := os.WriteFile(ov, overlay, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(gobin, "test", "-count=1", "-overlay", ov, "-run", "^("+strings.Join(m.caughtBy, "|")+")$", ".") //nolint:gosec // G204: the go command found on PATH, run on this package
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("mutant survived:\n%s", out)
			}
			if strings.Contains(string(out), "[build failed]") || strings.Contains(string(out), "[setup failed]") {
				t.Fatalf("mutant does not build:\n%s", out)
			}
			for _, name := range m.caughtBy {
				if !regexp.MustCompile(`--- FAIL: ` + regexp.QuoteMeta(name) + `\b`).Match(out) {
					t.Errorf("%s did not fail:\n%s", name, out)
				}
			}
		})
	}
}
