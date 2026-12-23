// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// infra/staging/upload-source-id.sh gives the scripts that upload a source the id a
// build names, only from an answer that pins the archive the API stored: commit_sha is
// ch- and source_digest, the digest 64 hex, the size a positive integer and the apps a
// list. hard-deadline-check.sh builds from it.
func TestTheStagingScriptsBuildOnlyASourceTheUploadAnswerPins(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	valid := `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":42,"apps":["app"]}`
	run := func(answer string) (string, error) {
		t.Helper()
		file := filepath.Join(t.TempDir(), "answer")
		if err := os.WriteFile(file, []byte(answer), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("bash", filepath.Join(repoRoot(), "infra", "staging", "upload-source-id.sh"), file).Output()
		return strings.TrimSpace(string(out)), err
	}
	if id, err := run(valid); err != nil || id != "ch-"+digest {
		t.Fatalf("a valid answer gave %q, %v", id, err)
	}
	for name, answer := range map[string]string{
		"a commit_sha alone":            `{"commit_sha":"src-1"}`,
		"a reference of another digest": `{"commit_sha":"ch-` + strings.Repeat("cd", 32) + `","source_digest":"` + digest + `","source_size":42,"apps":["app"]}`,
		"a digest that is not 64 hex":   `{"commit_sha":"ch-xyz","source_digest":"xyz","source_size":42,"apps":["app"]}`,
		"no size":                       `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","apps":["app"]}`,
		"a size of zero":                `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":0,"apps":["app"]}`,
		"a fractional size":             `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":1.5,"apps":["app"]}`,
		"no apps":                       `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":42}`,
		"an answer that is not JSON":    `<html>`,
		"an app that is null":           `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":42,"apps":[null]}`,
		"an app that is a number":       `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":42,"apps":[1]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if id, err := run(answer); err == nil || id != "" {
				t.Fatalf("%s gave %q, %v", answer, id, err)
			}
		})
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "staging", "hard-deadline-check.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `source_id=$(bash "$(dirname "$0")/upload-source-id.sh" "$WORK/answer")`) {
		t.Fatal("hard-deadline-check.sh does not take its source id from upload-source-id.sh")
	}
}
