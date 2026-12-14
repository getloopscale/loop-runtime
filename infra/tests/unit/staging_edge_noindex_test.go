// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"testing"
)

// Staging's platform hosts live under the company's own domain, and Google indexed them
// (auth and cloud showed up in Search Console for getloopscale.com in December 2026).
// Every site that EDGE_HOSTS opens tells crawlers to stay out: a robots.txt that disallows
// everything, and an X-Robots-Tag on every response. The header is deferred so that a
// header from the backend cannot replace it.
func TestStagingPlatformHostsAskCrawlersNotToIndexThem(t *testing.T) {
	site := caddySite(t, stagingCaddyfile(t), "{$EDGE_HOSTS}")

	if !regexp.MustCompile(`header >X-Robots-Tag "noindex, nofollow"`).MatchString(site) {
		t.Error("the platform hosts send no deferred X-Robots-Tag: noindex, nofollow")
	}
	if !regexp.MustCompile(`@robots path /robots\.txt`).MatchString(site) {
		t.Error("the platform hosts do not match /robots.txt")
	}
	if !regexp.MustCompile(`(?s)respond @robots "User-agent: \*\s+Disallow: /\s*" 200`).MatchString(site) {
		t.Error("the platform hosts do not answer /robots.txt with a Disallow of everything")
	}
}
