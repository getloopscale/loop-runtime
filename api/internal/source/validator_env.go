// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package source

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// Plan v1.2 T1.3 (cutover-deep-review-hardening): reserved environment
// variable key blocklist. Schema-level patternProperties + maxProperties +
// maxLength enforce POSIX key shape + bounded payload; this blocklist runs
// AFTER schema validation to reject keys whose presence would compromise the
// runtime container — even when the key shape matches POSIX.
//
// Categories blocked:
//   - PATH, HOME, USER, SHELL: shell/process discovery hijack
//   - LD_PRELOAD, LD_LIBRARY_PATH: dynamic linker hijack (Linux glibc)
//   - DYLD_*: macOS dynamic linker hijack (defensive — runtime is Linux)
//   - KUBERNETES_*: K8s service-discovery override (downward API conflict)
//   - LOOP_RUNTIME_* (prefix): platform-reserved variables (audit, billing, telemetry)
//
// EC-8 (v1.1 absorbed): the EnvBlocklistMode the caller passes lets ops roll
// the blocklist out as warn-only first (see EnvBlocklistMode below).
var reservedEnvKeys = map[string]struct{}{
	"PATH":            {},
	"HOME":            {},
	"USER":            {},
	"SHELL":           {},
	"LD_PRELOAD":      {},
	"LD_LIBRARY_PATH": {},
}

// runtimeHijackEnvPrefixes blocks any key starting with one of these strings.
// Order is insignificant — matching is OR over the slice.
//
// This is today the ONLY copy of the rule. Two others existed — in
// `services/deploycontracts/build_plan.go` and in `tools/loop-runtime-dockerfile-lint` — about
// SHADOWING what the platform injects (LOOP_RUNTIME_/AWS_/DO_/GOOGLE_/KUBERNETES_) in BUILD ARGS.
//
// Both left: the tool on 2026-08-19 (B-157), because the user-supplied Dockerfile path was
// removed in T2.2; and the `build_plan.go` one the same day (B-094), because it iterated
// `AppSpec.Env`, a field no production site populated. The loop never iterated. Guarding a
// rule on an empty road is the appearance of protection, not protection.
//
// THIS list is reachable and actually runs: it guards `ServiceEntry.Env` from
// services.json on every upload (validator_services.go), refusing the value at
// the boundary. Note that no production renderer sets AppManifestInput.Env
// today — the build path builds its render input from the build record, not
// from services.json — so the declared env does not yet reach the container.
// The guard is what must hold the day it does.
// It stops a tenant from HIJACKING THE PROCESS — see the
// categories above: LD_PRELOAD and DYLD_* load an attacker's library before the
// real one; PATH/SHELL redirect what gets executed.
//
// The two overlap on LOOP_RUNTIME_ and KUBERNETES_ because both threats need them, for
// different reasons — KUBERNETES_* overrides service discovery here, and is
// platform injection there.
//
// They shared this name until 2026-08-13, and the collision cost a backlog item
// filed on the false premise that they were three diverging copies of one rule
// (B-089, ADR docs/decisions.md). Naming
// the threat is what keeps the next reader from repeating it.
var runtimeHijackEnvPrefixes = []string{
	"DYLD_",
	"KUBERNETES_",
	"LOOP_RUNTIME_",
}

// EnvBlocklistMode is how a services.json env key on the reserved blocklist is
// handled. The composition root passes config.Config.EnvBlocklistMode (env
// LOOP_RUNTIME_ENV_BLOCKLIST_MODE), which config.Validate already restricts to these
// two values and refuses as warn in production.
type EnvBlocklistMode string

const (
	// EnvBlocklistEnforce rejects the payload with VALIDATION_FAILED — the
	// target steady state.
	EnvBlocklistEnforce EnvBlocklistMode = "enforce"
	// EnvBlocklistWarn logs and counts each violation and accepts the payload.
	EnvBlocklistWarn EnvBlocklistMode = "warn"
)

// warns reports whether the mode only warns. Anything but EnvBlocklistWarn —
// empty or unknown included — enforces: fail-closed per CLAUDE.md Error
// Handling §8.
func (m EnvBlocklistMode) warns() bool {
	return m == EnvBlocklistWarn
}

// isReservedEnvKey returns true when `key` matches the exact-block list OR
// any of the reserved prefixes. Case-sensitive — POSIX env vars are
// conventionally upper case and schema patternProperties already enforces it.
func isReservedEnvKey(key string) bool {
	if _, ok := reservedEnvKeys[key]; ok {
		return true
	}
	for _, prefix := range runtimeHijackEnvPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// validateReservedEnvKeys scans every service's env map and returns a
// ValidationError describing the first reserved key encountered (sorted
// deterministically for stable error messages). When mode is
// EnvBlocklistWarn, violations are logged but no error is returned.
//
// Returns nil when no violations are found OR when running in warn mode.
func validateReservedEnvKeys(manifest *ServicesManifest, mode EnvBlocklistMode, logger *slog.Logger) *ValidationError {
	if manifest == nil {
		return nil
	}

	type violation struct {
		service string
		key     string
	}
	var violations []violation

	for _, svc := range manifest.Services {
		// Sort keys for deterministic error output.
		keys := make([]string, 0, len(svc.Env))
		for k := range svc.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if isReservedEnvKey(k) {
				violations = append(violations, violation{service: svc.Name, key: k})
			}
		}
	}

	if len(violations) == 0 {
		return nil
	}

	first := violations[0]
	msg := fmt.Sprintf(
		"E-010: service %q sets reserved env var %q. Reserved keys: PATH, HOME, USER, SHELL, LD_PRELOAD, LD_LIBRARY_PATH, DYLD_*, KUBERNETES_*, LOOP_RUNTIME_*. Rename to an application-scoped key (e.g., APP_%s).",
		first.service, first.key, first.key,
	)

	if mode.warns() {
		// Warn mode: the upload IS accepted, so every violation is logged and
		// counted — the blast radius operators observe before flipping to
		// enforce.
		for _, v := range violations {
			logger.Warn("services.json reserved env key (warn-only mode)",
				"service", v.service, "key", v.key, "mode", string(mode))
			metrics.ServicesReservedEnvKeyAccepted.Inc()
		}
		return nil
	}

	// Enforce mode: reject with field-anchored validation error.
	// Sprint 4 EC-2 absorption: NewValidationError populates the Errors slice
	// alongside the legacy Field+Message scalars.
	return NewValidationError(
		fmt.Sprintf("/services/%s/env/%s", first.service, first.key),
		msg,
	)
}
