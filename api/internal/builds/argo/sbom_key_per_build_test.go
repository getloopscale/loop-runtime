// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"regexp"
	"testing"

	forge "github.com/getloopscale/argo-workflows-go"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

var sbomUploadKey = regexp.MustCompile(`aws s3 cp \S+ s3://[^/\s]+/(\S+)`)

// sbomKeyOf returns the object key the SBOM step of app uploads to in the workflow of spec.
func sbomKeyOf(t *testing.T, buildID, app string) string {
	t.Helper()
	spec := testSpec()
	spec.BuildID = buildID
	wf, err := NewWorkflowBuilder(testInfraParams()).Build(spec)
	if err != nil {
		t.Fatalf("build workflow of %s: %v", buildID, err)
	}
	for _, tmpl := range wf.Templates {
		if s, ok := tmpl.(*forge.Script); ok && s.Name == naming.SBOMStepName(app) {
			m := sbomUploadKey.FindStringSubmatch(s.Source)
			if m == nil {
				t.Fatalf("the SBOM step of %s uploads nowhere:\n%s", buildID, s.Source)
			}
			return m[1]
		}
	}
	t.Fatalf("the workflow of %s has no SBOM step for %s", buildID, app)
	return ""
}

// Two builds of one commit push two images (each under its own tag), so each SBOM needs
// its own object: a shared key lets the second build overwrite the SBOM the first
// release serves.
func TestTwoBuildsOfOneCommitUploadTheirSBOMsToDifferentKeys(t *testing.T) {
	first := sbomKeyOf(t, "build-00000000000000aa", "api")
	second := sbomKeyOf(t, "build-00000000000000bb", "api")

	if first == second {
		t.Errorf("both builds of the commit upload their SBOM to %s", first)
	}
}
