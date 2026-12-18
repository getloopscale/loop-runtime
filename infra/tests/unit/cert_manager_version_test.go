// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"regexp"
	"strconv"
	"testing"
)

// Cloudflare stopped returning zone_id in DNS record responses, and cert-manager before v1.17.1
// built the path of the challenge cleanup from it: DELETE "/zones//dns_records/<id>" failed
// forever (cert-manager/cert-manager#7540, fixed by #7549). An order for an apex and its
// wildcard holds two challenges for one TXT name, the second waits for the first to be cleaned
// up, and the certificate never issues. On 2026-12-18 the preprod core stage stalled on
// loopdatabases-proxy, waiting for that certificate (#765). Every cluster runs one cert-manager
// release, and it has the fix.
func TestEveryClusterRunsOneCertManagerThatCleansUpCloudflareChallenges(t *testing.T) {
	release := regexp.MustCompile(`chart: jetstack/cert-manager\n\s+version: v(\d+)\.(\d+)\.(\d+)`)
	versions := map[string]string{}
	for _, helmfile := range []string{"core", "build", "cell", "secrets"} {
		text := readRepoFile(t, "infra", "helmfile", helmfile+".helmfile.yaml.gotmpl")
		for _, m := range release.FindAllStringSubmatch(text, -1) {
			version := m[1] + "." + m[2] + "." + m[3]
			versions[helmfile] = version
			major, _ := strconv.Atoi(m[1])
			minor, _ := strconv.Atoi(m[2])
			patch, _ := strconv.Atoi(m[3])
			if major < 1 || (major == 1 && (minor < 17 || (minor == 17 && patch < 1))) {
				t.Errorf("the %s helmfile installs cert-manager v%s, which cannot clean up a Cloudflare DNS-01 challenge; v1.17.1 is the first release with the fix", helmfile, version)
			}
		}
	}
	if len(versions) == 0 {
		t.Fatal("no helmfile installs jetstack/cert-manager; revisit this test")
	}
	seen := ""
	for _, version := range versions {
		if seen != "" && version != seen {
			t.Errorf("the helmfiles install different cert-manager releases: %v", versions)
			break
		}
		seen = version
	}
}
