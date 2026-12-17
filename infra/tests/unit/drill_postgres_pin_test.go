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

// infra/tools/drill-postgres-pin.sh keeps the gitea-restore drill's PostgreSQL image on the newest
// published minor of its major, by digest (#699). The stand-in oras lists TAGS and resolves every
// tag to DIGEST.

const (
	drillPinnedDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	drillNewerDigest  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func runDrillPostgresPin(t *testing.T, pin, tags, digest string, args ...string) (out, file string, err error) {
	t.Helper()
	dir := t.TempDir()
	pinFile := filepath.Join(dir, "postgres_image.go")
	content := "package gitearestore\n\nconst PostgresImageDefault = \"" + pin + "\"\n"
	if err := os.WriteFile(pinFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	oras := `#!/usr/bin/env bash
case "$1 $2" in
  "repo tags") printf '%s\n' $TAGS ;;
  "resolve "*) echo "$DIGEST" ;;
  *) echo "unexpected oras $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "oras"), []byte(oras), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra", "tools", "drill-postgres-pin.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TAGS="+tags, "DIGEST="+digest,
		"DRILL_POSTGRES_PIN_FILE="+pinFile)
	raw, err := cmd.CombinedOutput()
	written, rerr := os.ReadFile(pinFile)
	if rerr != nil {
		t.Fatal(rerr)
	}
	return string(raw), string(written), err
}

const drillTags = "16 16-alpine 16.9-alpine 16.10-alpine 16.16-alpine 16.16-alpine3.22 16.16 17.8-alpine latest"

func TestTheDrillPinOnTheNewestMinorPasses(t *testing.T) {
	out, _, err := runDrillPostgresPin(t, "postgres:16.16-alpine@"+drillPinnedDigest, drillTags, drillPinnedDigest)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestADrillPinBehindTheNewestMinorFails(t *testing.T) {
	out, _, err := runDrillPostgresPin(t, "postgres:16.10-alpine@"+drillPinnedDigest, drillTags, drillNewerDigest)
	if err == nil || !strings.Contains(out, "postgres:16.16-alpine@"+drillNewerDigest) {
		t.Fatalf("err %v, output names no newer image: %s", err, out)
	}
}

func TestADrillPinWhoseTagMovedToAnotherDigestFails(t *testing.T) {
	if _, _, err := runDrillPostgresPin(t, "postgres:16.16-alpine@"+drillPinnedDigest, drillTags, drillNewerDigest); err == nil {
		t.Fatal("a pin whose tag names another digest now passed")
	}
}

func TestUpdateMovesTheDrillPinToTheNewestMinorOfItsMajor(t *testing.T) {
	out, file, err := runDrillPostgresPin(t, "postgres:16.10-alpine@"+drillPinnedDigest, drillTags, drillNewerDigest, "--update")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if want := `const PostgresImageDefault = "postgres:16.16-alpine@` + drillNewerDigest + `"`; !strings.Contains(file, want) {
		t.Errorf("pin file after --update:\n%s\nwant %s", file, want)
	}
}

func TestADrillPinNotPinnedByDigestFails(t *testing.T) {
	if _, _, err := runDrillPostgresPin(t, "postgres:16-alpine", drillTags, drillPinnedDigest); err == nil {
		t.Fatal("a pin without a digest passed")
	}
}

// The pin the drill ships with has the form the script reads.
func TestTheDrillsShippedPinHasTheFormThePinScriptReads(t *testing.T) {
	cmd := exec.Command("grep", "-E", `^const PostgresImageDefault = "postgres:[0-9]+\.[0-9]+-alpine@sha256:[0-9a-f]{64}"$`,
		filepath.Join(repoRoot(), "cmd", "loop-runtime-ops", "internal", "drill", "gitearestore", "postgres_image.go"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
