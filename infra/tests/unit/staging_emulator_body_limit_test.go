// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// docker push sends each image layer in one request, and the emulator refuses a body over
// 16 MiB unless EMULATOR_MAX_BODY_BYTES raises it. ECR takes a layer of up to 52,000 MiB,
// and the image size cap is enforced after the push, so staging must take a layer past the
// starter plan's 1 GiB cap: the image-size-cap journey pushes one of 1100 MiB, and at a
// 1 GiB ceiling its build failed in build-image-app before the cap was measured. The
// emulator holds the body in memory, so the ceiling stays at 2 GiB on a shared host.
func TestTheStagingEmulatorAcceptsALayerPastTheStarterImageCap(t *testing.T) {
	limit := emulatorEnvBytes(t, "EMULATOR_MAX_BODY_BYTES")
	if limit < 2<<30 {
		t.Errorf("EMULATOR_MAX_BODY_BYTES=%d, want at least 2 GiB (%d)", limit, int64(2<<30))
	}
}

// The emulated ECR holds at most 512 MiB unless EMULATOR_ECR_MAX_STORED_BYTES raises it,
// and the first tenant build on staging (a full Node.js stage plus its registry cache)
// was refused with 413 Payload Too Large past that. The registry lives in the
// emulator's memory, so the ceiling is sized to the host.
func TestTheStagingEmulatorHoldsTenantImagesUpToEightGibibytes(t *testing.T) {
	limit := emulatorEnvBytes(t, "EMULATOR_ECR_MAX_STORED_BYTES")
	if limit < 8<<30 {
		t.Errorf("EMULATOR_ECR_MAX_STORED_BYTES=%d, want at least 8 GiB (%d)", limit, int64(8<<30))
	}
}

// From aws-emulator v0.5.4 the emulated ECR keeps layer bytes in files under
// EMULATOR_ECR_BLOB_DIR, not in the emulator's memory, which on v0.5.3 grew to 10 GiB of
// resident memory with a day of tenant builds. Without the variable the files go to the
// system temporary directory, which is small or cleaned on some hosts, so staging names a
// directory on the data disk, under the emulator's own home.
func TestTheStagingEmulatorKeepsRegistryBlobsOnTheDataDisk(t *testing.T) {
	dir := emulatorEnv(t, "EMULATOR_ECR_BLOB_DIR")
	if !filepath.IsAbs(dir) || !strings.HasPrefix(filepath.Clean(dir), "/var/lib/aws-emulator/") {
		t.Errorf("EMULATOR_ECR_BLOB_DIR=%q, want an absolute directory under /var/lib/aws-emulator/", dir)
	}
}

// The emulator refuses to start when it cannot write EMULATOR_ECR_BLOB_DIR, so on a clean
// host the directory must exist before it starts. systemd creates the unit's
// StateDirectory under /var/lib, with the unit's user as its owner, before ExecStart, so
// the blob directory is declared as one.
func TestTheStagingEmulatorUnitCreatesItsBlobDirectory(t *testing.T) {
	dir := filepath.Clean(emulatorEnv(t, "EMULATOR_ECR_BLOB_DIR"))
	states := emulatorDirective(t, "StateDirectory")
	for _, state := range strings.Fields(states) {
		if filepath.Join("/var/lib", state) == dir {
			return
		}
	}
	t.Errorf("StateDirectory=%q does not create EMULATOR_ECR_BLOB_DIR=%q", states, dir)
}

// emulatorDirective reads a directive of the staging emulator unit; empty when it is unset.
func emulatorDirective(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "staging", "systemd", "aws-emulator.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, found := strings.CutPrefix(strings.TrimSpace(line), name+"="); found {
			return value
		}
	}
	return ""
}

// emulatorEnv reads a value the staging emulator unit sets in its environment.
func emulatorEnv(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "staging", "systemd", "aws-emulator.service"))
	if err != nil {
		t.Fatal(err)
	}
	prefix := "Environment=" + name + "="
	for _, line := range strings.Split(string(data), "\n") {
		if value, found := strings.CutPrefix(strings.TrimSpace(line), prefix); found {
			return value
		}
	}
	t.Fatalf("aws-emulator.service sets no %s", name)
	return ""
}

// emulatorEnvBytes reads a byte count the staging emulator unit sets in its environment.
func emulatorEnvBytes(t *testing.T, name string) int64 {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "staging", "systemd", "aws-emulator.service"))
	if err != nil {
		t.Fatal(err)
	}
	prefix := "Environment=" + name + "="
	for _, line := range strings.Split(string(data), "\n") {
		value, found := strings.CutPrefix(strings.TrimSpace(line), prefix)
		if !found {
			continue
		}
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			t.Fatalf("%s=%q is not a byte count: %v", name, value, err)
		}
		return limit
	}
	t.Fatalf("aws-emulator.service sets no %s", name)
	return 0
}

// The emulated S3 keeps objects in the emulator's memory and, by default, refuses a
// bucket past 1,000 objects or 64 MiB. Loki writes its chunks there, and reached that
// within hours, after which its writes were refused. The ceilings are sized to the
// host, and the total stays above what one bucket may hold.
func TestTheStagingEmulatorHoldsLokisChunksInS3(t *testing.T) {
	floors := map[string]int64{
		"EMULATOR_S3_MAX_OBJECTS_PER_BUCKET":      100_000,
		"EMULATOR_S3_MAX_OBJECT_BYTES_PER_BUCKET": 2 << 30,
		"EMULATOR_S3_MAX_OBJECTS_TOTAL":           250_000,
		"EMULATOR_S3_MAX_OBJECT_BYTES_TOTAL":      4 << 30,
	}
	got := make(map[string]int64, len(floors))
	for name, floor := range floors {
		got[name] = emulatorEnvBytes(t, name)
		if got[name] < floor {
			t.Errorf("%s=%d, want at least %d", name, got[name], floor)
		}
	}
	if got["EMULATOR_S3_MAX_OBJECTS_TOTAL"] < got["EMULATOR_S3_MAX_OBJECTS_PER_BUCKET"] ||
		got["EMULATOR_S3_MAX_OBJECT_BYTES_TOTAL"] < got["EMULATOR_S3_MAX_OBJECT_BYTES_PER_BUCKET"] {
		t.Errorf("the totals are below what one bucket may hold: %v", got)
	}
}
