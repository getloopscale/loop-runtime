// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"strconv"
	"testing"
)

// minPgBouncer is the lowest PgBouncer a Pooler may run: 1.26.2, for CVE-2026-145683.
var minPgBouncer = [3]int{1, 26, 2}

var pgBouncerImage = regexp.MustCompile(`^ghcr\.io/cloudnative-pg/pgbouncer:(\d+)\.(\d+)\.(\d+)[^@]*@sha256:[0-9a-f]{64}$`)

// Every Pooler names its PgBouncer image, pinned by digest and at least minPgBouncer. Left
// out, the image is the operator's default, which no review of this repository sees change.
func TestEveryPoolerRunsAPinnedPgBouncerOfAtLeast1262(t *testing.T) {
	cases := []struct {
		env   string
		extra []string
	}{
		{"staging", helmfileCoreEnv},
		{"preprod", append(append([]string{}, helmfileCoreEnv...), preprodOutputs...)},
	}
	poolers := 0
	for _, c := range cases {
		for _, release := range []string{"platform-postgres", "tenant-postgres-1"} {
			out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", c.env, release, "infra/helm/platform-postgres", c.extra...)
			for _, pooler := range renderedObjectsOfKind(t, out, "Pooler") {
				poolers++
				name := dig(pooler, "metadata", "name")
				image, _ := dig(pooler, "spec", "pgbouncer", "image").(string)
				m := pgBouncerImage.FindStringSubmatch(image)
				if m == nil {
					t.Errorf("%s %v: spec.pgbouncer.image = %q, want ghcr.io/cloudnative-pg/pgbouncer:<version>@sha256:<digest>", c.env, name, image)
					continue
				}
				var got [3]int
				for i := range got {
					got[i], _ = strconv.Atoi(m[i+1])
				}
				if got[0] < minPgBouncer[0] || got[0] == minPgBouncer[0] && (got[1] < minPgBouncer[1] || got[1] == minPgBouncer[1] && got[2] < minPgBouncer[2]) {
					t.Errorf("%s %v: PgBouncer %d.%d.%d, want at least %d.%d.%d", c.env, name, got[0], got[1], got[2], minPgBouncer[0], minPgBouncer[1], minPgBouncer[2])
				}
			}
		}
	}
	if poolers == 0 {
		t.Fatal("no Pooler rendered: the releases or the environments changed")
	}
}

// The platform cluster's own pooler, off in the environments that render one above, takes
// its image from the same value.
func TestPlatformPostgres_ThePoolerRunsTheChartsPgBouncer(t *testing.T) {
	pooler := renderedObject(t, renderPlatformPostgres(t, pooledPostgres), "Pooler", "platform-postgres-pooler")
	image, _ := dig(pooler, "spec", "pgbouncer", "image").(string)
	if !pgBouncerImage.MatchString(image) {
		t.Errorf("spec.pgbouncer.image = %q, want ghcr.io/cloudnative-pg/pgbouncer:<version>@sha256:<digest>", image)
	}
}
