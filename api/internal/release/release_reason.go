// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/events"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// ExtractReaperReason pulls the rich reaper_reason text from a release's
// side_effects JSON column. Returns empty string when no reaper reason is
// available (legacy releases, non-reaper failures).
//
// Plan T2.1 ADR D4 — build.error_message must propagate this rich text
// (WHAT timed out + LIKELY CAUSE + NEXT STEP) instead of the legacy
// "Release X failed: Y" technical string.
//
// EC-7 sanitization: the reaper text is human-authored in release_reaper.go.
// Defensive sanitization replaces CRLF/tabs with single spaces and trims
// excessive whitespace, preventing terminal mangling if reaper text changes.
func ExtractReaperReason(release *db.Release) string {
	if release == nil || len(release.SideEffects) == 0 {
		return ""
	}
	var sideEffects map[string]any
	if err := json.Unmarshal(release.SideEffects, &sideEffects); err != nil {
		return ""
	}
	raw, ok := sideEffects["reaper_reason"]
	if !ok {
		return ""
	}
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	return sanitizeReaperText(s)
}

// FormatBuildFailureReason builds the build.error_message text. Prefers the
// rich reaper_reason from release.side_effects when present; falls back to
// the legacy technical message otherwise.
//
// Plan T2.1 — closes F-S1-01 "Build failed: unknown error" symptom by giving
// the CLI a non-empty actionable message in all failure paths.
func FormatBuildFailureReason(release *db.Release) string {
	if release == nil {
		return "Deploy failed — no release context available. Run `loopscale logs --build <id>` for details."
	}
	if reason := ExtractReaperReason(release); reason != "" {
		return reason
	}
	if reason, _ := sideEffectString(release, failureReasonKey); reason != "" {
		return sanitizeReaperText(reason)
	}
	// Fallback when no reaper_reason (e.g., legacy releases pre-reaper or
	// non-timeout failures). Stays informative — uses release ID + status.
	return fmt.Sprintf("Release %s failed: %s. Run `loopscale logs --build <id>` for application context.",
		release.ID, release.Status)
}

// sanitizeReaperText replaces CRLF/tabs with single spaces and collapses
// consecutive whitespace. EC-7 defensive: prevents terminal mangling if a
// future reaper change introduces embedded control characters.
func sanitizeReaperText(s string) string {
	s = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ").Replace(s)
	// Collapse multiple spaces
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	return strings.TrimSpace(s)
}

// The side_effects keys a failure that is not the reaper's records its cause under.
const (
	failureReasonCodeKey = "failure_reason_code"
	failureReasonKey     = "failure_reason"
)

func sideEffectString(release *db.Release, key string) (string, bool) {
	if release == nil || len(release.SideEffects) == 0 {
		return "", false
	}
	var sideEffects map[string]any
	if json.Unmarshal(release.SideEffects, &sideEffects) != nil {
		return "", false
	}
	value, ok := sideEffects[key].(string)
	return value, ok
}

// FailureReasonOf is the reason_code of a release that ended in SYNC_FAILED or
// GIT_MIRROR_FAILED, for the build.failed event of its build. A refused sync
// records its code; the reaper records the event it ended the release with; a
// push that failed outright has neither.
func FailureReasonOf(release *db.Release) events.FailureReason {
	if code, _ := sideEffectString(release, failureReasonCodeKey); events.FailureReason(code).Valid() {
		return events.FailureReason(code)
	}
	reaperEvent, _ := sideEffectString(release, "reaper_event")
	switch {
	case release != nil && release.Status == string(statemachine.ReleaseGitMirrorFailed):
		if reaperEvent == string(statemachine.RPEventGitPushTimeout) {
			return events.FailureDeliveryTimeout
		}
		return events.FailureDelivery
	default:
		return events.FailureSyncTimeout
	}
}
