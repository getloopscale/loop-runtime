// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runSignScript runs a sign template's script with a cosign that records what it was asked to
// sign, with digest as the image step's reported digest. The container paths of the token and
// the outputs move into a directory of the test's own.
func runSignScript(t *testing.T, source, digest string) (signed string, err error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("oidc"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "signed")
	stub := "#!/bin/sh\ncase \"$1\" in sign) for a; do last=\"$a\"; done; printf '%s' \"$last\" > " + record + " ;; esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "cosign"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	source = strings.ReplaceAll(source, "/var/run/secrets/sigstore/token", filepath.Join(dir, "token"))
	source = strings.ReplaceAll(source, "/tmp/cosign-", filepath.Join(dir, "out-"))
	cmd := exec.Command("sh", "-c", source)
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "IMAGE_DIGEST=" + digest}
	out, err := cmd.CombinedOutput()
	b, _ := os.ReadFile(record)
	if err != nil {
		t.Logf("script output: %s", out)
	}
	return string(b), err
}

func TestSignScriptsSignTheReportedDigestAndNothingElse(t *testing.T) {
	good := "sha256:" + strings.Repeat("ab12", 16)
	for _, keyless := range []bool{false, true} {
		tmpl := cosignSignTemplateWithParams(CosignSignParams{AppName: "api", ImageTag: "registry.example/tn-1/api:c1", Keyless: keyless})
		signed, err := runSignScript(t, tmpl.Source, good)
		if err != nil || signed != "registry.example/tn-1/api:c1@"+good {
			t.Errorf("keyless=%t: signed %q, err %v; want the image by the reported digest", keyless, signed, err)
		}
		for _, bad := range []string{
			"",
			"sha512:" + strings.Repeat("ab12", 16),
			"sha256:" + strings.Repeat("ab12", 15),
			"sha256:" + strings.Repeat("AB12", 16),
			"sha256:" + strings.Repeat("ab12", 15) + "ab1;",
			"sha256:$(touch /tmp/x)" + strings.Repeat("a", 52),
		} {
			if signed, err := runSignScript(t, tmpl.Source, bad); err == nil || signed != "" {
				t.Errorf("keyless=%t: digest %q was signed (%q, err %v); want a refusal before cosign runs", keyless, bad, signed, err)
			}
		}
	}
}
