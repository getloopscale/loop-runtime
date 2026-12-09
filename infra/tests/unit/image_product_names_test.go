// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// An image someone pulls is named after the product, written as one word: loopruntime-api,
// loopedge, loopconsole, as the services already are (looptrace, loopmem, loopguardrails).
// Repositories and Go modules keep the hyphen (getloopscale/loop-runtime). The images this
// repository publishes and the ones staging pins moved to that rule together
// (getloopscale/loop-runtime#388); these tests keep an old name from coming back.

package unit

import (
	"regexp"
	"sort"
	"testing"

	"gopkg.in/yaml.v3"
)

var productImageName = regexp.MustCompile(`^loop[a-z]+(-[a-z]+)*$`)

// Images other repositories publish that still carry the old name. Each one leaves this
// list when its repository publishes the product name (getloopscale/loop-runtime#388).
var imagesAwaitingTheirRepository = map[string]bool{
	"loop-sandbox": true,
}

func TestEveryImageThisRepositoryPublishesHasTheProductName(t *testing.T) {
	for _, img := range planMatrix(t, loadReleaseArtifactsPlan(t)) {
		if !productImageName.MatchString(img.Image) {
			t.Errorf("release-artifacts.yml publishes %q; name it after the product in one word (loopruntime-api, loopedge)", img.Image)
		}
	}
}

func TestEveryImageStagingPinsHasTheProductName(t *testing.T) {
	var env struct {
		PlatformImages struct {
			Tags map[string]string `yaml:"tags"`
		} `yaml:"platformImages"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helmfile", "environments", "staging.yaml")), &env); err != nil {
		t.Fatalf("parse staging.yaml: %v", err)
	}
	var wrong []string
	for image := range env.PlatformImages.Tags {
		if !productImageName.MatchString(image) && !imagesAwaitingTheirRepository[image] {
			wrong = append(wrong, image)
		}
	}
	sort.Strings(wrong)
	if len(wrong) > 0 {
		t.Errorf("staging.yaml pins %v; name each image after the product in one word", wrong)
	}
}
