// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"fmt"
	"maps"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// firstEventCounters are labelled counters an alert reads whose series start at the first
// event of their kind, and that the journey does not cause on purpose. Each value says why.
// Each is judged by its counter's family (alertsignals.FirstEvent).
var firstEventCounters = map[string]string{
	// Causing one is not safe. Staging's traffic through Traefik was as low as 0.046 requests
	// per second on 2026-12-19, and there one 5xx is 6.8% of the alert's 5 minute rate, above
	// its 5%: each validation could send a person a warning about the test itself.
	`traefik_service_requests_total{code=~"5.."}`: "Traefik starts the series of a response code at its first response with that code, and a healthy platform answers no 5xx",
	// The same holds for the API, for the same reason: one 5xx caused on purpose would burn its
	// 99.9% budget. A zero series from boot would need a made up method and path, which every
	// dashboard grouped by path would then show (#1059).
	`loop_runtime_api_requests_total{status=~"5.."}`: "the API starts the series of a status at its first response with that status, and a healthy API answers no 5xx",
}

// withFirstEventCounters is unseen with the entries of firstEventCounters added. A selector in
// both is refused, so it has one excuse and one evidence.
func withFirstEventCounters(unseen map[string]alertsignals.Unseen) (map[string]alertsignals.Unseen, error) {
	out := maps.Clone(unseen)
	for selector, reason := range firstEventCounters {
		if _, ok := out[selector]; ok {
			return nil, fmt.Errorf("%s is excused twice", selector)
		}
		entry, err := alertsignals.FirstEvent(selector, reason)
		if err != nil {
			return nil, err
		}
		out[selector] = entry
	}
	return out, nil
}
