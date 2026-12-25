// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"fmt"
	"slices"
)

// SandboxDriverEnv names the driver the environment's sandbox service runs: "container" on
// staging (infra/staging/sandbox/compose.yaml), "firecracker" on preprod, where each sandbox
// is a microVM on cell-0's KVM node (infra/helmfile/values/preprod/loopsandbox.yaml.gotmpl).
const SandboxDriverEnv = "LOOP_RUNTIME_DOGFOOD_SANDBOX_DRIVER"

// sandboxCapabilitiesFor is what GET /v1/capabilities must report as supported under driver:
// what the sandbox journey and the console's sandbox screens use. Both drivers serve the same
// set today; a driver that stops serving one fails the journey here, by name.
func sandboxCapabilitiesFor(driver string) ([]string, error) {
	switch driver {
	case "container", "firecracker":
		return []string{"exec", "files", "sessions", "pty", "network", "pause"}, nil
	}
	return nil, fmt.Errorf("%s is %q: it must be container or firecracker", SandboxDriverEnv, driver)
}

// sandboxJourneyImage is the image the journeys create their sandboxes from where the
// deployment runs images. It is in the container driver's catalog.
const sandboxJourneyImage = "python:3.12-slim"

// sandboxImages is the images block of GET /v1/capabilities (getloopscale/loop-sandbox#107).
// Supported false means the runtime boots its own root filesystem and refuses a create that
// names an image; Allowed lists the images it runs, and an empty list means any.
type sandboxImages struct {
	Supported bool
	Allowed   []string
}

// sandboxImagesFrom reads the images block of a GET /v1/capabilities answer. A service with
// no such block predates the contract, and the journeys cannot know what to create.
func sandboxImagesFrom(caps map[string]any) (sandboxImages, error) {
	block, ok := caps["images"].(map[string]any)
	if !ok {
		return sandboxImages{}, fmt.Errorf("GET /v1/capabilities has no images block (getloopscale/loop-sandbox#107): %v", caps)
	}
	supported, ok := block["supported"].(bool)
	if !ok {
		return sandboxImages{}, fmt.Errorf("images.supported of GET /v1/capabilities is %v, not a boolean", block["supported"])
	}
	images := sandboxImages{Supported: supported}
	list, _ := block["allowed"].([]any)
	for _, img := range list {
		images.Allowed = append(images.Allowed, fmt.Sprint(img))
	}
	if supported && len(images.Allowed) > 0 && !slices.Contains(images.Allowed, sandboxJourneyImage) {
		return sandboxImages{}, fmt.Errorf("the deployment runs %v, and not %s, the image of the journeys", images.Allowed, sandboxJourneyImage)
	}
	return images, nil
}

// fit checks the images block against the environment's driver: the container driver runs
// images, and the firecracker driver boots its own root filesystem.
func (s sandboxImages) fit(driver string) error {
	if want := driver == "container"; s.Supported != want {
		return fmt.Errorf("images.supported is %t under the %s driver, want %t", s.Supported, driver, want)
	}
	return nil
}

// createBody adds the journey image to the body of a create where the deployment runs images.
// Elsewhere it leaves image out: the firecracker root filesystem has python3, which is what the
// journeys run, and no python or pip.
func (s sandboxImages) createBody(body map[string]any) map[string]any {
	if s.Supported {
		body["image"] = sandboxJourneyImage
	}
	return body
}
