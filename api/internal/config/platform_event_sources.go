// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// eventType is a dotted lower case name: database.read_only, deploy.succeeded. It matches
// platform_events_event_type_check (migration 000083).
var eventType = regexp.MustCompile(`^[a-z][a-z_]*(\.[a-z][a-z_]*)+$`)

// PlatformEventSources reads LOOP_RUNTIME_PLATFORM_EVENT_SOURCES: a JSON object from each
// service account that may post to /internal/v1/events to the event types it may post, as
// {"system:serviceaccount:loop-runtime-data-plane:loopdatabases":["database.read_only"]}.
// Unset is none, and the route stays off.
//
// A deploy type is refused: the API emits those itself, and a service that could post one
// would deliver a deploy that never happened to the tenant's webhooks.
func (c Config) PlatformEventSources() (map[string][]string, error) {
	if strings.TrimSpace(c.PlatformEventSourcesJSON) == "" {
		return nil, nil
	}
	var sources map[string][]string
	if err := json.Unmarshal([]byte(c.PlatformEventSourcesJSON), &sources); err != nil {
		return nil, fmt.Errorf("config: LOOP_RUNTIME_PLATFORM_EVENT_SOURCES is not a JSON object of service account to event types: %w", err)
	}
	for account, types := range sources {
		if !serviceAccountName.MatchString(account) {
			return nil, fmt.Errorf("config: LOOP_RUNTIME_PLATFORM_EVENT_SOURCES: %q is not system:serviceaccount:<namespace>:<name>", account)
		}
		if len(types) == 0 {
			return nil, fmt.Errorf("config: LOOP_RUNTIME_PLATFORM_EVENT_SOURCES: %s may post no event type; leave it out instead", account)
		}
		for _, t := range types {
			if !eventType.MatchString(t) {
				return nil, fmt.Errorf("config: LOOP_RUNTIME_PLATFORM_EVENT_SOURCES: %s: %q is not a dotted lower case event type", account, t)
			}
			if strings.HasPrefix(t, "deploy.") {
				return nil, fmt.Errorf("config: LOOP_RUNTIME_PLATFORM_EVENT_SOURCES: %s: %s is the API's own deploy event", account, t)
			}
		}
	}
	return sources, nil
}
